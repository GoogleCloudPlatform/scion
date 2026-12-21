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

package gemini

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type m = map[string]any

var (
	usageMsg  = m{"usageMetadata": m{"totalTokenCount": 7}}
	resumeMsg = m{"sessionResumptionUpdate": m{"newHandle": "h", "resumable": true}}
	partial   = m{"serverContent": m{"modelTurn": m{"parts": []any{m{"text": "par"}}}}}
)

// envelopeStall runs PlanUtterance against a server that sends beforeAudio
// right after setupComplete and afterActivityEnd once activityEnd arrives, then
// stalls; it returns the resulting diagnostics.
func envelopeStall(t *testing.T, req voiceproto.UtteranceRequest, beforeAudio, afterEnd []any) (*voiceproto.PlanPhaseError, error) {
	t.Helper()
	url := diagServer(t, func(conn *websocket.Conn) {
		if !answerSetup(conn) {
			return
		}
		for _, f := range beforeAudio {
			_ = conn.WriteJSON(f)
		}
		textTurn := req.Transcript != "" && len(req.AudioPCM16) == 0
		sent := false
		drain(conn, func(f map[string]any) {
			rt, _ := f["realtimeInput"].(map[string]any)
			_, isEnd := rt["activityEnd"]
			_, isText := f["clientContent"]
			if (isEnd || (textTurn && isText)) && !sent {
				sent = true
				for _, g := range afterEnd {
					_ = conn.WriteJSON(g)
				}
			}
		})
	})
	a := newDiagAdapter(t, url)
	_, err := a.PlanUtterance(context.Background(), req)
	return planPhaseOf(t, err), err
}

func TestPlanUtterance_EnvelopeDiagnostics(t *testing.T) {
	audio := voiceproto.UtteranceRequest{RequestID: "r1", AudioPCM16: shortAudio()}

	t.Run("sandwich_metadata_partial_metadata", func(t *testing.T) {
		pe, _ := envelopeStall(t, audio, nil, []any{usageMsg, partial, resumeMsg})
		d := pe.Envelope
		if pe.Phase != voiceproto.PlanPhaseLaterRead || d == nil {
			t.Fatalf("phase=%q diag=%v", pe.Phase, d)
		}
		if d.Count != 3 || d.First != voiceproto.EnvelopeKindUsageMetadata || d.Last != voiceproto.EnvelopeKindSessionResumptionUpdate {
			t.Fatalf("diag = %+v", d)
		}
		if !d.SawModelContent || d.SawInterrupted || d.SawGenerationComplete {
			t.Fatalf("flags = %+v", d)
		}
	})

	t.Run("mixed_envelope_sets_flags_and_mixed_kind", func(t *testing.T) {
		mixed := m{"usageMetadata": m{}, "serverContent": m{"generationComplete": true, "interrupted": true}}
		pe, _ := envelopeStall(t, audio, nil, []any{mixed})
		d := pe.Envelope
		if d.Count != 1 || d.First != voiceproto.EnvelopeKindMixed || d.Last != voiceproto.EnvelopeKindMixed {
			t.Fatalf("diag = %+v", d)
		}
		if d.SawModelContent || !d.SawInterrupted || !d.SawGenerationComplete {
			t.Fatalf("flags = %+v", d)
		}
	})

	t.Run("server_content_only_kind", func(t *testing.T) {
		pe, _ := envelopeStall(t, audio, nil, []any{partial})
		if d := pe.Envelope; d.First != voiceproto.EnvelopeKindServerContent || !d.SawModelContent {
			t.Fatalf("diag = %+v", d)
		}
	})

	t.Run("queued_status_before_audio", func(t *testing.T) {
		pe, _ := envelopeStall(t, audio, []any{resumeMsg}, nil)
		d := pe.Envelope
		if d.Count != 1 || d.First != voiceproto.EnvelopeKindSessionResumptionUpdate || d.Last != d.First {
			t.Fatalf("diag = %+v", d)
		}
		if d.FirstAfterActivityEndMS == nil || *d.FirstAfterActivityEndMS < 0 {
			t.Fatalf("FirstAfterActivityEndMS = %v, want present", d.FirstAfterActivityEndMS)
		}
		if d.SawModelContent || d.SawInterrupted || d.SawGenerationComplete {
			t.Fatalf("flags = %+v", d)
		}
	})

	t.Run("unknown_and_empty_kinds_do_not_leak_keys", func(t *testing.T) {
		const secretKey = "sk-dyn-key-9191"
		const secretVal = "SECRET_VALUE_QQQ"
		pe, err := envelopeStall(t, audio, nil, []any{
			m{secretKey: secretVal},
			m{},
		})
		d := pe.Envelope
		if d.Count != 2 || d.First != voiceproto.EnvelopeKindUnknown || d.Last != voiceproto.EnvelopeKindEmpty {
			t.Fatalf("diag = %+v", d)
		}
		for _, s := range []string{fmt.Sprintf("%+v", *d), fmt.Sprintf("%#v", *d), err.Error(), pe.Error()} {
			if strings.Contains(s, secretKey) || strings.Contains(s, secretVal) {
				t.Fatalf("dynamic key/value leaked: %q", s)
			}
		}
	})

	t.Run("text_only_omits_activity_end_delay", func(t *testing.T) {
		pe, _ := envelopeStall(t, voiceproto.UtteranceRequest{RequestID: "r1", Transcript: "hello"}, nil, []any{usageMsg})
		d := pe.Envelope
		if d.Count != 1 || d.FirstAfterActivityEndMS != nil {
			t.Fatalf("diag = %+v, want count=1 and no delay", d)
		}
	})

	t.Run("no_envelope_omits_delay_and_kinds", func(t *testing.T) {
		pe, _ := envelopeStall(t, audio, nil, nil)
		d := pe.Envelope
		if pe.Phase != voiceproto.PlanPhaseFirstRead || d.Count != 0 || d.First != "" || d.Last != "" || d.FirstAfterActivityEndMS != nil {
			t.Fatalf("phase=%q diag=%+v", pe.Phase, d)
		}
	})
}

// Terminal envelopes keep their behavior and carry no phase diagnostics.
func TestPlanUtterance_EnvelopeDiagnosticsLeaveTerminalHandlingUnchanged(t *testing.T) {
	audio := voiceproto.UtteranceRequest{RequestID: "r1", AudioPCM16: shortAudio()}
	run := func(t *testing.T, frames ...any) (voiceproto.ProviderPlan, error) {
		url := diagServer(t, func(conn *websocket.Conn) {
			if !answerSetup(conn) {
				return
			}
			drain(conn, func(f map[string]any) {
				if rt, _ := f["realtimeInput"].(map[string]any); rt != nil {
					if _, ok := rt["activityEnd"]; ok {
						for _, g := range frames {
							_ = conn.WriteJSON(g)
						}
					}
				}
			})
		})
		return newDiagAdapter(t, url).PlanUtterance(context.Background(), audio)
	}

	t.Run("turn_complete_with_leading_metadata", func(t *testing.T) {
		plan, err := run(t, usageMsg, m{"serverContent": m{"turnComplete": true}})
		if err != nil || plan.ToolCall != nil || plan.DirectReply != "" {
			t.Fatalf("plan=%+v err=%v, want empty plan", plan, err)
		}
	})
	t.Run("tool_call", func(t *testing.T) {
		plan, err := run(t, m{"toolCall": m{"functionCalls": []any{
			m{"id": "c1", "name": sendAgentMessageToolName, "args": m{"body": "hi"}},
		}}})
		if err != nil || plan.ToolCall == nil || plan.ToolCall.ProviderToolCallID != "c1" {
			t.Fatalf("plan=%+v err=%v, want tool call", plan, err)
		}
	})
	t.Run("go_away", func(t *testing.T) {
		_, err := run(t, m{"goAway": m{"timeLeft": "5s"}})
		if err == nil || !strings.Contains(err.Error(), "goAway") {
			t.Fatalf("err = %v, want goAway error", err)
		}
		var pe *voiceproto.PlanPhaseError
		if asPlanPhase(err, &pe) {
			t.Fatalf("goAway must remain untagged, got %+v", pe)
		}
	})
}

func asPlanPhase(err error, target **voiceproto.PlanPhaseError) bool {
	return errors.As(err, target)
}
