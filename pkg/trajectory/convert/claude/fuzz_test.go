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

package claude_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
)

type fuzzCursor struct {
	data []byte
	pos  int
}

func (c *fuzzCursor) nextByte() byte {
	if c.pos >= len(c.data) {
		return 0
	}
	b := c.data[c.pos]
	c.pos++
	return b
}

func (c *fuzzCursor) nextN(n int) []byte {
	if n <= 0 || c.pos >= len(c.data) {
		return nil
	}
	end := c.pos + n
	if end > len(c.data) {
		end = len(c.data)
	}
	out := c.data[c.pos:end]
	c.pos = end
	return out
}

func (c *fuzzCursor) nextString(allowHuge bool) string {
	mode := c.nextByte() % 10
	switch mode {
	case 0:
		return ""
	case 1:
		return "req_01" + strings.Repeat("A", 16+int(c.nextByte()%8))
	case 2:
		return "r:iter:1"
	case 3:
		return "claude-sonnet-4-6"
	case 4:
		return "<synthetic>"
	case 5:
		// Escapable HTML / control characters.
		patterns := []string{"<", ">", "&", "\x00", "\x01", "\"", "\\", "%3A:"}
		p := patterns[int(c.nextByte())%len(patterns)]
		rep := 1 + int(c.nextByte()%32)
		if allowHuge && c.nextByte()%8 == 0 {
			rep = 200_000 + int(c.nextByte())*512
		}
		return strings.Repeat(p, rep)
	case 6:
		// Invalid UTF-8 bytes.
		rep := 1 + int(c.nextByte()%32)
		if allowHuge && c.nextByte()%8 == 0 {
			rep = 100_000 + int(c.nextByte())*256
		}
		return strings.Repeat("\xff\xfe\x80", rep)
	case 7:
		if allowHuge {
			rep := 512 + int(c.nextByte())*4096
			return strings.Repeat("X", rep)
		}
		return fmt.Sprintf("id-%d", c.nextByte())
	default:
		raw := c.nextN(int(c.nextByte() % 24))
		return string(raw)
	}
}

func (c *fuzzCursor) nextAnyValue(allowHuge bool) any {
	switch c.nextByte() % 7 {
	case 0:
		return nil
	case 1:
		return c.nextByte()%2 == 0
	case 2:
		return int64(c.nextByte()) - 64
	case 3:
		return float64(c.nextByte()) / 10.0
	case 4:
		return c.nextString(allowHuge)
	case 5:
		return []any{c.nextString(false), int(c.nextByte()), map[string]any{"type": "text", "text": c.nextString(false)}}
	default:
		return map[string]any{"stdout": c.nextString(false), "stderr": c.nextString(false)}
	}
}

func (c *fuzzCursor) maybeMangleType(v any, allowHuge bool) any {
	if c.nextByte()%10 == 0 {
		return c.nextAnyValue(allowHuge)
	}
	return v
}

func buildFuzzTranscripts(data []byte) ([]convert.File, string) {
	cur := &fuzzCursor{data: data}
	mode := cur.nextByte() % 3

	harnessVer := ""
	switch cur.nextByte() % 4 {
	case 0:
		harnessVer = "2.1.296"
	case 1:
		harnessVer = "3.0.1"
	case 2:
		harnessVer = ""
	case 3:
		harnessVer = cur.nextString(true)
	}

	// Mode 0: feed raw fuzz bytes directly as a JSONL transcript.
	if mode == 0 {
		return []convert.File{
			{
				NativeRelativePath: ".claude/projects/-workspace/raw-fuzz.jsonl",
				Generation:         0,
				Reader:             bytes.NewReader(data),
			},
		}, harnessVer
	}

	// Modes 1 & 2: structured adversarial transcript generator covering long
	// identifiers, escapable bytes, invalid UTF-8, many tool calls, session
	// switches, generations, and replays.
	numFiles := 1 + int(cur.nextByte()%3)
	type builtFile struct {
		rel  string
		gen  int
		body string
	}
	built := make([]builtFile, 0, numFiles)
	nextGenByRel := make(map[string]int, numFiles)
	var prevLines []string

	for fi := 0; fi < numFiles; fi++ {
		isSub := cur.nextByte()%4 == 0
		rel := fmt.Sprintf(".claude/projects/-workspace/sess-%d.jsonl", fi)
		if isSub {
			rel = fmt.Sprintf(".claude/projects/-workspace/sess-0/subagents/agent-sub%d.jsonl", fi)
		} else if fi > 0 && cur.nextByte()%2 == 0 {
			// Same path, strictly increasing generation (unique (rel, gen) per contract).
			rel = ".claude/projects/-workspace/sess-0.jsonl"
		}
		gen := nextGenByRel[rel]
		nextGenByRel[rel] = gen + 1

		var sb strings.Builder
		numEvents := 1 + int(cur.nextByte()%18)
		curSess := fmt.Sprintf("sess-%d", fi)
		for ei := 0; ei < numEvents && cur.pos < len(cur.data); ei++ {
			// Occasional replay of an earlier line.
			if len(prevLines) > 0 && cur.nextByte()%6 == 0 {
				line := prevLines[int(cur.nextByte())%len(prevLines)]
				sb.WriteString(line)
				sb.WriteByte('\n')
				continue
			}
			// Occasional mid-file sessionId switch.
			if cur.nextByte()%5 == 0 {
				curSess = cur.nextString(true)
			}

			kind := cur.nextByte() % 8
			var line string
			switch kind {
			case 0: // user text (with optional type-varied native fields)
				obj := map[string]any{
					"type":          "user",
					"uuid":          cur.maybeMangleType(cur.nextString(false), false),
					"sessionId":     cur.maybeMangleType(curSess, false),
					"version":       cur.maybeMangleType(cur.nextString(false), false),
					"timestamp":     cur.maybeMangleType("2026-11-28T10:00:00Z", false),
					"toolUseResult": cur.nextAnyValue(false),
					"message": cur.maybeMangleType(map[string]any{
						"role":    "user",
						"content": cur.nextString(true),
					}, false),
				}
				b, _ := json.Marshal(obj)
				line = string(b)
			case 1: // assistant with text/thinking/tool_use/usage
				msgID := cur.nextString(true)
				reqID := cur.nextString(true)
				model := cur.nextString(true)
				numTools := int(cur.nextByte() % 6)
				if cur.nextByte()%16 == 0 {
					// Burst of many tool calls on one turn.
					numTools = 160 + int(cur.nextByte()%64)
				}
				content := []any{
					map[string]any{"type": "text", "text": cur.nextString(true)},
					map[string]any{"type": "thinking", "thinking": cur.nextString(false)},
				}
				for ti := 0; ti < numTools; ti++ {
					content = append(content, map[string]any{
						"type":  "tool_use",
						"id":    fmt.Sprintf("toolu_%d_%s", ti, cur.nextString(false)),
						"name":  cur.nextString(ti == 0),
						"input": map[string]any{"arg": cur.nextString(ti == 0)},
					})
				}
				usage := map[string]any{
					"input_tokens":                cur.maybeMangleType(int64(cur.nextByte()), false),
					"output_tokens":               cur.maybeMangleType(int64(cur.nextByte()), false),
					"cache_read_input_tokens":     cur.maybeMangleType(int64(cur.nextByte()), false),
					"cache_creation_input_tokens": cur.maybeMangleType(int64(cur.nextByte()), false),
					"cache_creation":              cur.nextAnyValue(false),
					"service_tier":                cur.maybeMangleType(cur.nextString(false), false),
					"speed":                       cur.maybeMangleType(cur.nextString(false), false),
				}
				if cur.nextByte()%4 == 0 {
					usage["iterations"] = cur.maybeMangleType([]any{
						map[string]any{
							"type":          "advisor_message",
							"model":         cur.maybeMangleType(cur.nextString(false), false),
							"input_tokens":  cur.maybeMangleType(int64(cur.nextByte()), false),
							"output_tokens": cur.maybeMangleType(int64(cur.nextByte()), false),
							"costUSD":       cur.nextAnyValue(false),
						},
						map[string]any{
							"type":          "message",
							"model":         cur.maybeMangleType(cur.nextString(false), false),
							"input_tokens":  cur.maybeMangleType(int64(cur.nextByte()), false),
							"output_tokens": cur.maybeMangleType(int64(cur.nextByte()), false),
						},
					}, false)
				}
				obj := map[string]any{
					"type":              "assistant",
					"uuid":              cur.maybeMangleType(cur.nextString(false), false),
					"sessionId":         cur.maybeMangleType(curSess, false),
					"agentId":           cur.maybeMangleType(cur.nextString(true), false),
					"version":           cur.maybeMangleType(cur.nextString(true), false),
					"timestamp":         cur.maybeMangleType("2026-11-28T10:00:01Z", false),
					"cwd":               cur.maybeMangleType(cur.nextString(true), false),
					"requestId":         cur.maybeMangleType(reqID, false),
					"costUSD":           cur.nextAnyValue(false),
					"isSidechain":       cur.maybeMangleType(isSub, false),
					"isCompactSummary":  cur.nextAnyValue(false),
					"isApiErrorMessage": cur.maybeMangleType(cur.nextByte()%8 == 0, false),
					"message": map[string]any{
						"id":            cur.maybeMangleType(msgID, false),
						"role":          "assistant",
						"model":         cur.maybeMangleType(model, false),
						"stop_reason":   cur.maybeMangleType(cur.nextString(false), false),
						"stop_sequence": cur.maybeMangleType(cur.nextString(true), false),
						"content":       content,
						"usage":         cur.maybeMangleType(usage, false),
					},
				}
				b, _ := json.Marshal(obj)
				line = string(b)
			case 2: // user tool_result with varied toolUseResult JSON types
				obj := map[string]any{
					"type":          "user",
					"uuid":          cur.maybeMangleType(cur.nextString(false), false),
					"sessionId":     cur.maybeMangleType(curSess, false),
					"timestamp":     "2026-11-28T10:00:02Z",
					"toolUseResult": cur.nextAnyValue(false),
					"message": map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{
								"type":        "tool_result",
								"tool_use_id": fmt.Sprintf("toolu_0_%s", cur.nextString(false)),
								"is_error":    cur.nextAnyValue(false),
								"content":     cur.nextString(true),
							},
						},
					},
				}
				b, _ := json.Marshal(obj)
				line = string(b)
			case 3: // api_error (possibly without any ids)
				obj := map[string]any{
					"type":      "api_error",
					"sessionId": curSess,
					"timestamp": "2026-11-28T10:00:03Z",
					"error":     cur.nextAnyValue(false),
				}
				if cur.nextByte()%2 == 0 {
					obj["requestId"] = cur.nextString(true)
				}
				b, _ := json.Marshal(obj)
				line = string(b)
			case 4: // summary / compaction
				obj := map[string]any{
					"type":      "summary",
					"subtype":   cur.nextAnyValue(false),
					"sessionId": curSess,
					"timestamp": "2026-11-28T10:00:04Z",
					"summary":   cur.maybeMangleType(cur.nextString(true), false),
				}
				b, _ := json.Marshal(obj)
				line = string(b)
			case 5: // image block with hostile media_type
				obj := map[string]any{
					"type":      "assistant",
					"uuid":      cur.nextString(false),
					"sessionId": curSess,
					"timestamp": "2026-11-28T10:00:05Z",
					"message": map[string]any{
						"id":    cur.nextString(false),
						"role":  "assistant",
						"model": "claude-sonnet-4-6",
						"content": []any{
							map[string]any{
								"type": "image",
								"source": map[string]any{
									"type":       "base64",
									"media_type": cur.nextString(true),
									"data":       "AAAA",
								},
							},
						},
					},
				}
				b, _ := json.Marshal(obj)
				line = string(b)
			case 6: // every native field assigned an arbitrary JSON type
				obj := map[string]any{
					"type":              cur.nextAnyValue(false),
					"subtype":           cur.nextAnyValue(false),
					"uuid":              cur.nextAnyValue(false),
					"sessionId":         cur.nextAnyValue(false),
					"agentId":           cur.nextAnyValue(false),
					"version":           cur.nextAnyValue(false),
					"timestamp":         cur.nextAnyValue(false),
					"cwd":               cur.nextAnyValue(false),
					"gitBranch":         cur.nextAnyValue(false),
					"requestId":         cur.nextAnyValue(false),
					"speed":             cur.nextAnyValue(false),
					"costUSD":           cur.nextAnyValue(false),
					"isSidechain":       cur.nextAnyValue(false),
					"isCompactSummary":  cur.nextAnyValue(false),
					"isApiErrorMessage": cur.nextAnyValue(false),
					"error":             cur.nextAnyValue(false),
					"summary":           cur.nextAnyValue(false),
					"userType":          cur.nextAnyValue(false),
					"message":           cur.nextAnyValue(false),
					"toolUseResult":     cur.nextAnyValue(false),
				}
				b, _ := json.Marshal(obj)
				line = string(b)
			default: // corrupt / raw invalid UTF-8 line
				line = "{corrupt " + cur.nextString(false)
			}
			sb.WriteString(line)
			sb.WriteByte('\n')
			if len(prevLines) < 8 {
				prevLines = append(prevLines, line)
			}
		}
		// Optional partial trailing line without '\n'.
		if cur.nextByte()%5 == 0 {
			sb.WriteString(`{"type":"user","partial":`)
		}
		built = append(built, builtFile{rel: rel, gen: gen, body: sb.String()})
	}

	files := make([]convert.File, 0, len(built))
	for _, bf := range built {
		files = append(files, convert.File{
			NativeRelativePath: bf.rel,
			Generation:         bf.gen,
			Reader:             strings.NewReader(bf.body),
		})
	}
	return files, harnessVer
}

func runAndEncode(conv *claude.Converter, files []convert.File, harnessVer string) ([][]byte, error) {
	var lines [][]byte
	err := conv.Convert(context.Background(), convert.Input{
		Files:          files,
		HarnessVersion: harnessVer,
		RunID:          "run-fuzz",
		AgentID:        "agent-fuzz",
	}, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		if len(b) > 0 {
			lines = append(lines, b)
		}
		return nil
	})
	return lines, err
}

func FuzzClaudeConverter(f *testing.F) {
	// Seed corpus covering raw JSONL, valid transcripts, hostile identifiers,
	// escapable bytes, invalid UTF-8, tool bursts, session switches, and replays.
	f.Add([]byte(`{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01AAAAAAAAAAAAAAAA","message":{"id":"m1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"))
	f.Add([]byte{1, 0, 1, 0, 5, 7, 1, 5, 0, 0, 5, 0, 0, 5, 0, 0, 16, 1, 5, 0, 0})
	f.Add([]byte{2, 2, 2, 0, 0, 5, 1, 6, 0, 0, 2, 3, 2, 5, 1, 3, 0, 4, 5, 6, 7})
	f.Add([]byte{0, 0, '{', '"', 't', 'y', 'p', 'e', '"', ':', 0xff, 0xfe, '\n'})
	f.Add([]byte{1, 1, 2, 1, 0, 1, 0, 0, 2, 0, 3, 1, 1, 2, 2, 3, 3, 4, 4, 5, 5})

	conv := claude.New()
	f.Fuzz(func(t *testing.T, data []byte) {
		files1, harnessVer := buildFuzzTranscripts(data)
		lines1, err := runAndEncode(conv, files1, harnessVer)
		if err != nil {
			t.Fatalf("Convert run 1 returned error: %v", err)
		}

		// Rebuild identical inputs in reversed slice order to verify determinism.
		files2, _ := buildFuzzTranscripts(data)
		for i, j := 0, len(files2)-1; i < j; i, j = i+1, j-1 {
			files2[i], files2[j] = files2[j], files2[i]
		}
		lines2, err := runAndEncode(conv, files2, harnessVer)
		if err != nil {
			t.Fatalf("Convert run 2 returned error: %v", err)
		}
		if len(lines1) != len(lines2) {
			t.Fatalf("non-deterministic line count: %d vs %d", len(lines1), len(lines2))
		}
		for i := range lines1 {
			if !bytes.Equal(lines1[i], lines2[i]) {
				t.Fatalf("non-deterministic bytes on line %d", i)
			}
		}

		seenDedupe := make(map[string]struct{})
		prevStepBySession := make(map[string]int)
		stepSessions := make(map[string]bool)
		metaSessions := make(map[string]bool)

		for i, line := range lines1 {
			if len(line) > telemetrycontract.MaxNormalizerLineBytes {
				t.Fatalf("line %d exceeded MaxNormalizerLineBytes: %d > %d", i, len(line), telemetrycontract.MaxNormalizerLineBytes)
			}
			var env struct {
				Type      string          `json:"type"`
				SessionID string          `json:"session_id"`
				Step      json.RawMessage `json:"step"`
			}
			if err := json.Unmarshal(line, &env); err != nil {
				t.Fatalf("line %d invalid JSON: %v", i, err)
			}
			switch env.Type {
			case convert.RecordTypeUsage:
				u, _, err := telemetrycontract.ValidateUsageRecordLine(line, claude.HarnessName)
				if err != nil {
					t.Fatalf("line %d ValidateUsageRecordLine failed: %v", i, err)
				}
				if _, dup := seenDedupe[u.DedupeKey]; dup {
					t.Fatalf("line %d duplicate dedupe_key %q", i, u.DedupeKey)
				}
				seenDedupe[u.DedupeKey] = struct{}{}
			case convert.RecordTypeATIFStep:
				sid, st, err := telemetrycontract.ValidateATIFStepLine(line, prevStepBySession[env.SessionID])
				if err != nil {
					t.Fatalf("line %d ValidateATIFStepLine failed: %v", i, err)
				}
				if err := atifv18.ValidateStepJSON(env.Step); err != nil {
					t.Fatalf("line %d ValidateStepJSON failed: %v", i, err)
				}
				prevStepBySession[sid] = st.StepID
				stepSessions[sid] = true
			case convert.RecordTypeSessionMeta:
				meta, _, err := telemetrycontract.ValidateSessionMetaLine(line, claude.HarnessName)
				if err != nil {
					t.Fatalf("line %d ValidateSessionMetaLine failed: %v", i, err)
				}
				if metaSessions[meta.SessionID] {
					t.Fatalf("line %d duplicate session_meta for session %q", i, meta.SessionID)
				}
				metaSessions[meta.SessionID] = true
			default:
				t.Fatalf("line %d unexpected type %q", i, env.Type)
			}
		}

		for sid := range stepSessions {
			if !metaSessions[sid] {
				t.Fatalf("session %q emitted steps without session_meta", sid)
			}
		}
	})
}
