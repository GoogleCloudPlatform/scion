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

package kittest_test

import (
	"math"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
)

type kitFuzzCursor struct {
	d []byte
	p int
}

func (c *kitFuzzCursor) b() byte {
	if c.p >= len(c.d) {
		return 0
	}
	x := c.d[c.p]
	c.p++
	return x
}

func (c *kitFuzzCursor) s(huge bool) string {
	switch c.b() % 10 {
	case 0:
		return ""
	case 1:
		return "a"
	case 2:
		return strings.Repeat("<", 1+int(c.b()))
	case 3:
		// Raw invalid UTF-8 bytes (exercises wire U+FFFD collapsing).
		return strings.Repeat("\xff", 1+int(c.b()%4))
	case 4:
		return strings.Repeat("\xfe", 1+int(c.b()%4))
	case 5:
		n := 250 + int(c.b()%20)
		return strings.Repeat("x", n)
	case 6:
		if huge {
			return strings.Repeat("\x01", 200_000+int(c.b())*1000)
		}
		return "h:" + kit.SHA256Hex16(strings.Repeat("x", 300))
	case 7:
		return "a:b%"
	case 8:
		return "\u2028&"
	default:
		n := int(c.b() % 12)
		if c.p+n > len(c.d) {
			n = len(c.d) - c.p
		}
		if n < 0 {
			n = 0
		}
		out := string(c.d[c.p : c.p+n])
		c.p += n
		return out
	}
}

func fuzzInt64Ptr(c *kitFuzzCursor) *int64 {
	switch c.b() % 4 {
	case 0:
		return nil
	case 1:
		v := int64(-1)
		return &v
	case 2:
		v := int64(math.MaxInt64)
		return &v
	default:
		v := int64(c.b())
		return &v
	}
}

func fuzzRelPath(c *kitFuzzCursor, isSub bool) string {
	switch c.b() % 5 {
	case 0:
		// Contiguous invalid UTF-8 bytes (350..900 raw bytes, raw <= 1024).
		n := 350 + int(c.b())*2
		comp := strings.Repeat("\xff", n)
		if isSub {
			half := 180 + int(c.b())
			comp = strings.Repeat("\xff", half)
			return ".claude/projects/-w/" + comp + "/subagents/agent-" + comp + ".jsonl"
		}
		return ".claude/projects/-w/" + comp + ".jsonl"
	case 1:
		// Interleaved invalid UTF-8 bytes (a\xff) that expand > 1024 bytes
		// after UTF-8 sanitization while staying <= 1024 raw bytes.
		pairs := 180 + int(c.b()) // 360..870 raw bytes -> 720..1740 sanitized bytes
		comp := strings.Repeat("a\xff", pairs)
		if isSub {
			half := 110 + int(c.b()%120)
			comp = strings.Repeat("a\xff", half)
			return ".claude/projects/-w/" + comp + "/subagents/agent-" + comp + ".jsonl"
		}
		return ".claude/projects/-w/" + comp + ".jsonl"
	case 2:
		// Shared relPath across multiple sessions to exercise session_key disambiguation.
		return ".claude/projects/-w/shared.jsonl"
	default:
		if isSub {
			return ".claude/projects/-w/" + c.s(false) + "/subagents/agent-" + c.s(false) + ".jsonl"
		}
		return ".claude/projects/-w/" + c.s(false) + ".jsonl"
	}
}

// FuzzKitEmitter directly fuzzes kit.Emitter + kit.SessionTracker with raw
// adversarial bytes (including invalid UTF-8, long invalid-UTF-8 relPaths,
// oversized fields, escapable control bytes, h: hash-form collisions, hostile
// shape gates, non-sequential step IDs, shared relPaths, and malformed stats)
// and verifies every output stream through kittest.ValidateOutputLines (which
// runs the convert job's REAL acceptance path in pkg/trajectory/convjob/stream).
func FuzzKitEmitter(f *testing.F) {
	f.Add([]byte("seed"))
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20})
	f.Add([]byte{2, 3, 0, 4, 0, 6, 0, 1, 0, 3, 0, 4, 1, 2, 3, 4})
	f.Add([]byte{0, 6, 255, 254, 0, 0, 2, 1, 5, 200, 0, 1, 2, 3})

	f.Fuzz(func(t *testing.T, data []byte) {
		c := &kitFuzzCursor{d: data}
		var lines [][]byte

		// Occasionally install a hostile pass-through ShapeGateRequestID to
		// verify degraded usage wire-form capping holds under adversarial gates.
		var shapeGate func(string) string
		if c.b()%4 == 0 {
			shapeGate = func(raw string) string { return raw }
		}

		em, err := kit.NewEmitter(kit.Config{
			Harness:            "claude",
			ParserVersion:      "claude-1",
			AgentName:          "claude-code",
			ShapeGateRequestID: shapeGate,
		}, func(r convert.Record) error {
			b, err := convert.MarshalRecord(r)
			if err != nil {
				return err
			}
			lines = append(lines, b)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var sids []string
		for i := 0; i < 1+int(c.b()%3); i++ {
			rawSID := c.s(false)
			isSub := c.b()%3 == 0
			sess := em.Sessions().Ensure(rawSID, fuzzRelPath(c, isSub), isSub, c.s(false), c.s(false))
			sids = append(sids, sess.SessionID)
		}

		for op := 0; op < int(c.b()%12) && c.p < len(c.d); op++ {
			sid := sids[int(c.b())%len(sids)]
			switch c.b() % 3 {
			case 0:
				var dk string
				if c.b()%3 == 0 {
					dk = c.s(false) // raw unprefixed or invalid UTF-8 key
				} else {
					dk = kit.BuildDedupeKey("claude", c.s(false), c.s(false))
				}
				if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
					SessionID:          sid,
					NativeRequestIDRaw: c.s(c.b()%5 == 0),
					DedupeKey:          dk,
					EventTS:            []string{"2026-01-01T00:00:00Z", "", "bad"}[c.b()%3],
					Model:              c.s(true),
					Status:             []string{"ok", "error", "x"}[c.b()%3],
					Calls:              int64(c.b() % 2),
					Input:              fuzzInt64Ptr(c),
					Output:             fuzzInt64Ptr(c),
					CacheRead:          fuzzInt64Ptr(c),
					CacheWrite:         fuzzInt64Ptr(c),
					TokenStatus:        []string{telemetrycontract.TokenStatusReported, "zz"}[c.b()%2],
					SubagentID:         c.s(true),
					ServiceTier:        c.s(false),
				}); err != nil {
					t.Fatalf("EmitUsage error: %v", err)
				}
			case 1:
				src := []string{"agent", "user", "system", "bogus"}[c.b()%4]
				stepID := em.Sessions().NextStepID(sid)
				if c.b()%5 == 0 {
					// Deliberately inject non-sequential / extreme step IDs.
					stepID = []int{0, 5, 99, math.MaxInt32}[c.b()%4]
				}
				st := &atifv18.Step{
					StepID:  stepID,
					Source:  src,
					Message: atifv18.TextMessage(c.s(true)),
				}
				switch src {
				case "agent":
					m := c.s(false)
					st.ModelName = &m
					st.Metrics = &atifv18.Metrics{
						PromptTokens: nil,
						Extra: map[string]any{
							"scion": map[string]any{
								"input":    5,
								c.s(false): c.s(true),
							},
						},
					}
					for k := 0; k < int(c.b()%4); k++ {
						id := c.s(false)
						st.ToolCalls = append(st.ToolCalls, atifv18.ToolCall{
							ToolCallID:   id,
							FunctionName: c.s(false),
							Arguments:    map[string]any{"a": c.s(true)},
						})
						txt := atifv18.TextMessage(c.s(true))
						if st.Observation == nil {
							st.Observation = &atifv18.Observation{}
						}
						st.Observation.Results = append(st.Observation.Results, atifv18.ObservationResult{
							SourceCallID: &id,
							Content:      &txt,
						})
					}
				case "user":
					st.Extra = map[string]any{"scion": map[string]any{"scion_input_channel": "unknown"}}
				}
				if err := em.EmitStep(sid, st); err != nil {
					t.Fatalf("EmitStep error: %v", err)
				}
			case 2:
				if s := em.Sessions().Get(sid); s != nil {
					s.AddStat(c.s(false), int(c.b()))
					s.RecordParseError(c.s(true))
				}
			}
		}

		if err := em.EmitAllSessionMeta(c.s(false), nil); err != nil {
			t.Fatalf("EmitAllSessionMeta error: %v", err)
		}

		// Verify through the convert job's REAL acceptance oracle + strict checks.
		kittest.ValidateOutputLines(t, "claude", lines, nil)
	})
}
