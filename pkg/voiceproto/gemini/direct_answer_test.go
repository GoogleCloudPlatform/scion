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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func startDirectAnswerGeminiServer(t *testing.T, script providertest.DirectAnswerScript) (string, *providertest.PromptCapture) {
	t.Helper()
	capture := &providertest.PromptCapture{}
	pcm := makeDeterministicPCM(0xDA000001, voiceproto.DefaultAudioFormat(), 2)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		toolFree := false
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			if setupRaw, ok := raw["setup"]; ok {
				var sp setupPayload
				if err := json.Unmarshal(setupRaw, &sp); err == nil {
					toolFree = len(sp.Tools) == 0
					if !toolFree && sp.SystemInstruction != nil {
						for _, p := range sp.SystemInstruction.Parts {
							if p.Text != "" {
								capture.RecordSystemInstruction(p.Text)
							}
						}
					}
				}
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}

			if _, ok := raw["toolResponse"]; ok {
				switch script.Mode {
				case "read_projects":
					_ = conn.WriteJSON(audioChunkMsg(pcm, script.ReadAnswer, true))
				default:
					text := script.ReceiptText
					if text == "" {
						text = "Sent."
					}
					_ = conn.WriteJSON(audioChunkMsg(pcm, text, true))
				}
				continue
			}

			isTurn := false
			if _, ok := raw["clientContent"]; ok {
				isTurn = true
			} else if rtRaw, ok := raw["realtimeInput"]; ok {
				var rt realtimeInputPayload
				if err := json.Unmarshal(rtRaw, &rt); err == nil && rt.ActivityEnd != nil {
					isTurn = true
				}
			}
			if !isTurn {
				continue
			}

			if toolFree {
				// Isolated synthesis: speak (and report) the text asked for.
				spoken := script.ReplyText
				var turnEnv clientContentEnvelope
				rawEnv, _ := json.Marshal(raw)
				if err := json.Unmarshal(rawEnv, &turnEnv); err == nil && len(turnEnv.ClientContent.Turns) > 0 && len(turnEnv.ClientContent.Turns[0].Parts) > 0 {
					spoken = turnEnv.ClientContent.Turns[0].Parts[0].Text
					if payload, ok := extractOfferJSONPayload(spoken); ok {
						spoken = payload
					}
				}
				_ = conn.WriteJSON(audioChunkMsg(pcm, spoken, true))
				continue
			}

			switch script.Mode {
			case "send":
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{{
							"id":   "fc_send_1",
							"name": sendAgentMessageToolName,
							"args": map[string]any{
								"target_hint":  script.TargetHint,
								"project_hint": script.ProjectHint,
								"body":         script.Body,
							},
						}},
					},
				})
			case "read_projects":
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{{
							"id":   "fc_read_projects_1",
							"name": recall.ToolName,
							"args": map[string]any{
								"facts": []map[string]any{
									{"kind": string(recall.KindProjects)},
								},
							},
						}},
					},
				})
			default:
				_ = conn.WriteJSON(audioChunkMsg(pcm, script.ReplyText, true))
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), capture
}

// TestDirectAnswerConformance_Gemini runs the shared P2 direct-answer,
// canonical clarification, truthful-limitation, and regression matrix against
// the real Gemini Live adapter over an offline fake WebSocket.
func TestDirectAnswerConformance_Gemini(t *testing.T) {
	providertest.DirectAnswerConformance(t, func(t *testing.T, directory []voiceproto.DirectoryAgent, recallEnabled bool, script providertest.DirectAnswerScript) providertest.DirectAnswerSubject {
		wsURL, capture := startDirectAnswerGeminiServer(t, script)
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        directory,
			RecallEnabled:    recallEnabled,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		return providertest.DirectAnswerSubject{
			Provider:            adapter,
			PromptCapture:       capture,
			CachesPlanningAudio: true,
		}
	})
}

func TestGeminiPlanUtterance_DirectOutcomeStructuredFields(t *testing.T) {
	dir := providertest.DirectAnswerDirectory()

	t.Run("direct_answer_populates_structured_outcome", func(t *testing.T) {
		wsURL, _ := startDirectAnswerGeminiServer(t, providertest.DirectAnswerScript{
			Mode:      "direct",
			ReplyText: "An hour and a half.",
		})
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u1",
			RequestID:   "req_1",
			Transcript:  "How much time is there between two and three thirty?",
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.ToolCall != nil || plan.ReadCall != nil {
			t.Fatalf("expected no tool/read call, got %+v", plan)
		}
		if plan.Direct == nil || plan.Direct.Kind != voiceproto.DirectOutcomeAnswer || plan.Direct.Text != "An hour and a half." {
			t.Fatalf("Direct = %+v, want DirectOutcomeAnswer", plan.Direct)
		}
	})

	t.Run("clarification_hub_renders_canonical_with_candidates", func(t *testing.T) {
		wsURL, _ := startDirectAnswerGeminiServer(t, providertest.DirectAnswerScript{
			Mode:      "direct",
			ReplyText: "Do you mean Alpha's reporter or Beta's reporter?",
		})
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u2",
			RequestID:   "req_2",
			Transcript:  "Ask the reporter for an update",
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Direct == nil || plan.Direct.Kind != voiceproto.DirectOutcomeClarification {
			t.Fatalf("Direct = %+v, want DirectOutcomeClarification", plan.Direct)
		}
		if plan.Direct.Text != "Which reporter did you mean: alpha or beta?" {
			t.Fatalf("Direct.Text = %q, want canonical question", plan.Direct.Text)
		}
		if len(plan.Direct.Candidates) != 2 {
			t.Fatalf("Direct.Candidates = %+v, want 2 authorized candidates", plan.Direct.Candidates)
		}
	})

	t.Run("ambiguous_transcript_fallback_discards_rejected_audio", func(t *testing.T) {
		wsURL, _ := startDirectAnswerGeminiServer(t, providertest.DirectAnswerScript{
			Mode:      "direct",
			ReplyText: "I sent your message to reporter.",
		})
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u3",
			RequestID:   "req_3",
			Transcript:  "Ask the reporter for an update",
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Direct == nil || plan.Direct.Kind != voiceproto.DirectOutcomeClarification {
			t.Fatalf("Direct = %+v, want fallback DirectOutcomeClarification", plan.Direct)
		}
		if plan.Direct.Text != "Which reporter did you mean: alpha or beta?" {
			t.Fatalf("Direct.Text = %q, want canonical fallback", plan.Direct.Text)
		}
		// Rejected model audio must NOT be cached under u3.
		if _, handled, _ := adapter.TryTakeLocalSpeech(context.Background(), "u3", plan.Direct.Text, voiceproto.DefaultAudioFormat()); handled {
			t.Fatal("rejected model audio was cached on AmbiguousTranscriptFallback path")
		}
	})
}
