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

package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func startDirectAnswerOpenAIServer(t *testing.T, script providertest.DirectAnswerScript) (string, *providertest.PromptCapture) {
	t.Helper()
	capture := &providertest.PromptCapture{}
	pcm := makeDeterministicPCM(0xDA000002, voiceproto.DefaultAudioFormat(), 2)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		if err := conn.WriteJSON(map[string]any{
			"type":    "session.created",
			"session": map[string]any{"type": "realtime"},
		}); err != nil {
			return
		}

		toolFree := false
		awaitingToolFollowup := false
		askedText := ""
		respSeq := 0
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			var evType string
			_ = json.Unmarshal(raw["type"], &evType)

			switch evType {
			case "session.update":
				var su struct {
					Session struct {
						Instructions string     `json:"instructions"`
						Tools        []wireTool `json:"tools"`
					} `json:"session"`
				}
				if err := json.Unmarshal(mustMarshal(raw), &su); err == nil {
					toolFree = len(su.Session.Tools) == 0
					if !toolFree && su.Session.Instructions != "" {
						capture.RecordSystemInstruction(su.Session.Instructions)
					}
				}
				_ = conn.WriteJSON(map[string]any{
					"type": "session.updated",
					"session": map[string]any{
						"type": "realtime",
						"audio": map[string]any{
							"input": map[string]any{
								"format":         map[string]any{"type": "audio/pcm", "rate": 24000},
								"turn_detection": nil,
							},
						},
					},
				})

			case "input_audio_buffer.commit":
				_ = conn.WriteJSON(map[string]any{
					"type":    "input_audio_buffer.committed",
					"item_id": "item_audio_1",
				})

			case "conversation.item.create":
				var item struct {
					Item struct {
						Type string `json:"type"`
					} `json:"item"`
				}
				if err := json.Unmarshal(mustMarshal(raw), &item); err == nil && item.Item.Type == "function_call_output" {
					awaitingToolFollowup = true
				}
				var ci conversationItemCreateEvent
				if err := json.Unmarshal(mustMarshal(raw), &ci); err == nil {
					for _, c := range ci.Item.Content {
						if c.Text != "" {
							askedText = c.Text
						}
					}
				}

			case "response.create":
				respSeq++
				respID := fmt.Sprintf("resp_%d", respSeq)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})

				if toolFree {
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio.delta",
						"response_id": respID,
						"delta":       base64.StdEncoding.EncodeToString(pcm),
					})
					if askedText != "" {
						// Isolated synthesis speaks (and reports) the text asked for.
						_ = conn.WriteJSON(map[string]any{
							"type":        "response.output_audio_transcript.done",
							"response_id": respID,
							"transcript":  askedText,
						})
					}
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.done",
						"response_id": respID,
						"response":    map[string]any{"id": respID, "status": "completed"},
					})
					continue
				}

				if awaitingToolFollowup {
					awaitingToolFollowup = false
					transcript := script.ReceiptText
					if script.Mode == "read_projects" {
						transcript = script.ReadAnswer
					}
					if transcript == "" {
						transcript = "Sent."
					}
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio.delta",
						"response_id": respID,
						"delta":       base64.StdEncoding.EncodeToString(pcm),
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio_transcript.done",
						"response_id": respID,
						"transcript":  transcript,
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.done",
						"response_id": respID,
						"response":    map[string]any{"id": respID, "status": "completed"},
					})
					continue
				}

				switch script.Mode {
				case "send":
					argsBytes, _ := json.Marshal(map[string]any{
						"target_hint":  script.TargetHint,
						"project_hint": script.ProjectHint,
						"body":         script.Body,
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.function_call_arguments.done",
						"response_id": respID,
						"item_id":     "item_fc_1",
						"call_id":     "call_send_1",
						"name":        sendAgentMessageToolName,
						"arguments":   string(argsBytes),
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.done",
						"response_id": respID,
						"response":    map[string]any{"id": respID, "status": "completed"},
					})

				case "read_projects":
					argsBytes, _ := json.Marshal(map[string]any{
						"facts": []map[string]any{
							{"kind": string(recall.KindProjects)},
						},
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.function_call_arguments.done",
						"response_id": respID,
						"item_id":     "item_read_1",
						"call_id":     "call_read_projects_1",
						"name":        recall.ToolName,
						"arguments":   string(argsBytes),
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.done",
						"response_id": respID,
						"response":    map[string]any{"id": respID, "status": "completed"},
					})

				default:
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_text.delta",
						"response_id": respID,
						"delta":       script.ReplyText,
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.done",
						"response_id": respID,
						"response":    map[string]any{"id": respID, "status": "completed"},
					})
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), capture
}

// TestDirectAnswerConformance_OpenAI runs the shared P2 direct-answer,
// canonical clarification, truthful-limitation, and regression matrix against
// the real OpenAI Realtime adapter over an offline fake WebSocket.
func TestDirectAnswerConformance_OpenAI(t *testing.T) {
	providertest.DirectAnswerConformance(t, func(t *testing.T, directory []voiceproto.DirectoryAgent, recallEnabled bool, script providertest.DirectAnswerScript) providertest.DirectAnswerSubject {
		wsURL, capture := startDirectAnswerOpenAIServer(t, script)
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
			Provider:      adapter,
			PromptCapture: capture,
		}
	})
}

func TestOpenAIPlanUtterance_DirectOutcomeStructuredFields(t *testing.T) {
	dir := providertest.DirectAnswerDirectory()

	t.Run("direct_answer_populates_structured_outcome", func(t *testing.T) {
		wsURL, _ := startDirectAnswerOpenAIServer(t, providertest.DirectAnswerScript{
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
		wsURL, _ := startDirectAnswerOpenAIServer(t, providertest.DirectAnswerScript{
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

	t.Run("ambiguous_transcript_fallback_populates_candidates", func(t *testing.T) {
		wsURL, _ := startDirectAnswerOpenAIServer(t, providertest.DirectAnswerScript{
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
		if len(plan.Direct.Candidates) != 2 {
			t.Fatalf("Direct.Candidates = %+v, want 2 authorized candidates", plan.Direct.Candidates)
		}
	})
}
