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

package voice

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

type mockOpenAIRoute struct {
	targetHint      string
	projectHint     string
	body            string
	clarifyText     string
	inputTranscript string
	evidenceMode    providertest.EvidenceMode
	// lateFinalDelay, when positive with inputTranscript set, delivers the
	// final input transcription this long after response.done.
	lateFinalDelay time.Duration
	// lateFinalWrongItem delivers the late final under an unrelated item id.
	lateFinalWrongItem bool
	// transcriptionFailed emits conversation.item.input_audio_transcription.failed
	// so the OpenAI adapter seals Unavailable per-turn evidence.
	transcriptionFailed bool
	// toolName/toolArgs, when set, replace the default send_agent_message call.
	toolName string
	toolArgs map[string]any
}

// mockOpenAIServer is a local offline fake OpenAI Realtime GA WebSocket server
// used by limiter, handler, and Hub integration tests.
type mockOpenAIServer struct {
	srv *httptest.Server

	mu                  sync.Mutex
	payloadRoutes       map[string]mockOpenAIRoute // key = base64(first 8 bytes of PCM16)
	defaultRoute        *mockOpenAIRoute
	promptCapture       *providertest.PromptCapture
	receiptTextOverride func(resp map[string]any) string
	omitReceiptAudio    bool
	failSynthesis       bool
	planCalls           int
	receiptCalls        int
	synthesisCalls      int
	synthesisToolsSeen  []int
	planToolsJSON       []string // declared planning tools, one entry per planning connection
	voicesSeen          []string
	openConns           atomic.Int32
	closedConns         atomic.Int32
	nextRespID          atomic.Int64
	nextCallID          atomic.Int64
	nextItemID          atomic.Int64
}

func newMockOpenAIServer(t *testing.T) *mockOpenAIServer {
	t.Helper()
	m := &mockOpenAIServer{
		payloadRoutes: make(map[string]mockOpenAIRoute),
		promptCapture: &providertest.PromptCapture{},
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.openConns.Add(1)
		defer func() {
			_ = conn.Close()
			m.openConns.Add(-1)
			m.closedConns.Add(1)
		}()

		// 1. Send session.created
		if err := conn.WriteJSON(map[string]any{
			"type": "session.created",
			"session": map[string]any{
				"id":   "sess_mock",
				"type": "realtime",
			},
		}); err != nil {
			return
		}

		// 2. Expect session.update
		var upd struct {
			Type    string `json:"type"`
			Session struct {
				Instructions string `json:"instructions"`
				Tools        []any  `json:"tools"`
				Audio        struct {
					Input struct {
						TurnDetection any `json:"turn_detection"`
					} `json:"input"`
					Output struct {
						Voice string `json:"voice"`
					} `json:"output"`
				} `json:"audio"`
			} `json:"session"`
		}
		if err := conn.ReadJSON(&upd); err != nil || upd.Type != "session.update" {
			return
		}
		isSynthConn := len(upd.Session.Tools) == 0
		if !isSynthConn && upd.Session.Instructions != "" {
			m.promptCapture.RecordSystemInstruction(upd.Session.Instructions)
		}
		m.mu.Lock()
		if isSynthConn {
			m.synthesisToolsSeen = append(m.synthesisToolsSeen, len(upd.Session.Tools))
		} else {
			tb, _ := json.Marshal(upd.Session.Tools)
			m.planToolsJSON = append(m.planToolsJSON, string(tb))
		}
		if upd.Session.Audio.Output.Voice != "" {
			m.voicesSeen = append(m.voicesSeen, upd.Session.Audio.Output.Voice)
		}
		m.mu.Unlock()

		if err := conn.WriteJSON(map[string]any{
			"type": "session.updated",
			"session": map[string]any{
				"id":   "sess_mock",
				"type": "realtime",
				"audio": map[string]any{
					"input": map[string]any{
						"format":         map[string]any{"type": "audio/pcm", "rate": 24000},
						"turn_detection": nil,
					},
				},
			},
		}); err != nil {
			return
		}

		var (
			audioBuf         bytes.Buffer
			pendingOutput    map[string]any
			hasPendingOut    bool
			hasCommittedPCM  bool
			pendingSynthText string
			committedItemID  string
		)

		for {
			var ev struct {
				Type  string `json:"type"`
				Audio string `json:"audio"`
				Item  *struct {
					Type    string `json:"type"`
					Role    string `json:"role"`
					CallID  string `json:"call_id"`
					Output  string `json:"output"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"item"`
			}
			if err := conn.ReadJSON(&ev); err != nil {
				return
			}

			switch ev.Type {
			case "input_audio_buffer.append":
				if decoded, decErr := base64.StdEncoding.DecodeString(ev.Audio); decErr == nil {
					audioBuf.Write(decoded)
				}

			case "input_audio_buffer.commit":
				hasCommittedPCM = true
				committedItemID = fmt.Sprintf("item_oa_%d", m.nextItemID.Add(1))
				_ = conn.WriteJSON(map[string]any{
					"type":    "input_audio_buffer.committed",
					"item_id": committedItemID,
				})

			case "conversation.item.create":
				if ev.Item == nil {
					continue
				}
				switch ev.Item.Type {
				case "function_call_output":
					var parsed map[string]any
					_ = json.Unmarshal([]byte(ev.Item.Output), &parsed)
					pendingOutput = parsed
					hasPendingOut = true
				case "message":
					for _, c := range ev.Item.Content {
						if c.Type == "input_text" && c.Text != "" {
							pendingSynthText = c.Text
							break
						}
					}
				}

			case "response.create":
				respID := fmt.Sprintf("resp_%d", m.nextRespID.Add(1))

				if isSynthConn {
					m.mu.Lock()
					m.synthesisCalls++
					fail := m.failSynthesis
					m.mu.Unlock()

					_ = conn.WriteJSON(map[string]any{
						"type":     "response.created",
						"response": map[string]any{"id": respID},
					})
					if !fail {
						pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
						_ = conn.WriteJSON(map[string]any{
							"type":        "response.output_audio.delta",
							"response_id": respID,
							"delta":       base64.StdEncoding.EncodeToString(pcm),
						})
						if pendingSynthText != "" {
							_ = conn.WriteJSON(map[string]any{
								"type":        "response.output_audio_transcript.delta",
								"response_id": respID,
								"delta":       pendingSynthText,
							})
							_ = conn.WriteJSON(map[string]any{
								"type":        "response.output_audio_transcript.done",
								"response_id": respID,
								"transcript":  pendingSynthText,
							})
						}
					}
					pendingSynthText = ""
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id":     respID,
							"status": "completed",
						},
					})
					continue
				}

				if hasPendingOut {
					hasPendingOut = false
					resp := pendingOutput
					pendingOutput = nil

					m.mu.Lock()
					m.receiptCalls++
					overrideFn := m.receiptTextOverride
					omitAudio := m.omitReceiptAudio
					m.mu.Unlock()

					text := defaultMockOpenAIReceiptText(resp)
					if overrideFn != nil {
						if custom := overrideFn(resp); custom != "" {
							text = custom
						}
					}

					_ = conn.WriteJSON(map[string]any{
						"type":     "response.created",
						"response": map[string]any{"id": respID},
					})
					if !omitAudio {
						pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
						_ = conn.WriteJSON(map[string]any{
							"type":        "response.output_audio.delta",
							"response_id": respID,
							"delta":       base64.StdEncoding.EncodeToString(pcm),
						})
					}
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio_transcript.delta",
						"response_id": respID,
						"delta":       text,
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio_transcript.done",
						"response_id": respID,
						"transcript":  text,
					})
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id":     respID,
							"status": "completed",
						},
					})
					continue
				}

				// Planning turn
				m.mu.Lock()
				m.planCalls++
				var route mockOpenAIRoute
				var matched bool
				if hasCommittedPCM {
					sig := ""
					if audioBuf.Len() >= 8 {
						sig = base64.StdEncoding.EncodeToString(audioBuf.Bytes()[:8])
					}
					route, matched = m.payloadRoutes[sig]
				}
				if !matched && m.defaultRoute != nil {
					route = *m.defaultRoute
					matched = true
				}
				m.mu.Unlock()
				audioBuf.Reset()
				hasCommittedPCM = false

				if !matched {
					route = mockOpenAIRoute{targetHint: "unknown-target", body: "unmatched"}
				}

				if committedItemID != "" {
					switch {
					case route.transcriptionFailed:
						_ = conn.WriteJSON(map[string]any{
							"type":    "conversation.item.input_audio_transcription.failed",
							"item_id": committedItemID,
							"error":   map[string]any{"message": "synthetic transcription failure"},
						})
					case route.evidenceMode == providertest.EvidenceConflicting:
						_ = conn.WriteJSON(map[string]any{
							"type":       "conversation.item.input_audio_transcription.completed",
							"item_id":    committedItemID,
							"transcript": "play it",
						})
						_ = conn.WriteJSON(map[string]any{
							"type":       "conversation.item.input_audio_transcription.completed",
							"item_id":    committedItemID,
							"transcript": "never mind cancel that",
						})
					case route.evidenceMode == providertest.EvidenceBeforeTool && route.inputTranscript != "":
						_ = conn.WriteJSON(map[string]any{
							"type":       "conversation.item.input_audio_transcription.completed",
							"item_id":    committedItemID,
							"transcript": route.inputTranscript,
						})
					}
				}

				_ = conn.WriteJSON(map[string]any{
					"type":     "response.created",
					"response": map[string]any{"id": respID},
				})

				if route.clarifyText != "" {
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_text.delta",
						"response_id": respID,
						"delta":       route.clarifyText,
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_text.done",
						"response_id": respID,
						"text":        route.clarifyText,
					})
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id":     respID,
							"status": "completed",
						},
					})
					continue
				}

				callID := fmt.Sprintf("call_oa_%d", m.nextCallID.Add(1))
				callName := "send_agent_message"
				callArgs := map[string]any{
					"target_hint":  route.targetHint,
					"project_hint": route.projectHint,
					"body":         route.body,
				}
				if route.toolName != "" {
					callName, callArgs = route.toolName, route.toolArgs
				}
				argsBytes, _ := json.Marshal(callArgs)
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_item.added",
					"response_id": respID,
					"item": map[string]any{
						"id":      "item_" + callID,
						"type":    "function_call",
						"call_id": callID,
						"name":    callName,
					},
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.function_call_arguments.delta",
					"response_id": respID,
					"item_id":     "item_" + callID,
					"call_id":     callID,
					"delta":       string(argsBytes),
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.function_call_arguments.done",
					"response_id": respID,
					"item_id":     "item_" + callID,
					"call_id":     callID,
					"name":        callName,
					"arguments":   string(argsBytes),
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_item.done",
					"response_id": respID,
					"item": map[string]any{
						"id":        "item_" + callID,
						"type":      "function_call",
						"call_id":   callID,
						"name":      callName,
						"arguments": string(argsBytes),
					},
				})
				_ = conn.WriteJSON(map[string]any{
					"type": "response.done",
					"response": map[string]any{
						"id":     respID,
						"status": "completed",
						"output": []map[string]any{
							{
								"id":        "item_" + callID,
								"type":      "function_call",
								"call_id":   callID,
								"name":      callName,
								"arguments": string(argsBytes),
							},
						},
					},
				})
				if route.lateFinalDelay > 0 && route.inputTranscript != "" && committedItemID != "" {
					time.Sleep(route.lateFinalDelay)
					itemID := committedItemID
					if route.lateFinalWrongItem {
						itemID = "item_unrelated"
					}
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    itemID,
						"transcript": route.inputTranscript,
					})
				}
			}
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func defaultMockOpenAIReceiptText(resp map[string]any) string {
	outcome, _ := resp["outcome"].(string)
	recip, _ := resp["recipient"].(string)
	proj, _ := resp["project"].(string)
	switch outcome {
	case string(voiceproto.ToolOutcomeAccepted):
		if proj != "" {
			return "Sent to " + recip + " in project " + proj + "."
		}
		return "Sent to " + recip + "."
	case string(voiceproto.ToolOutcomeAmbiguous):
		cands, _ := resp["candidates"].([]any)
		names := make([]string, 0, len(cands))
		for _, c := range cands {
			if cm, ok := c.(map[string]any); ok {
				aid, _ := cm["agent_id"].(string)
				cp, _ := cm["project"].(string)
				names = append(names, aid+" ("+cp+")")
			}
		}
		return "Which agent should I contact: " + strings.Join(names, " or ") + "?"
	case string(voiceproto.ToolOutcomeDenied):
		reason, _ := resp["reason"].(string)
		return "Cannot send to " + recip + ": " + reason + "."
	default:
		return "Delivery status for " + recip + " is unknown; checking with the hub."
	}
}

func (m *mockOpenAIServer) wsURL() string {
	return "ws" + strings.TrimPrefix(m.srv.URL, "http")
}

func (m *mockOpenAIServer) registerPCMRoute(pcm []byte, route mockOpenAIRoute) {
	sig := base64.StdEncoding.EncodeToString(pcm[:8])
	m.mu.Lock()
	m.payloadRoutes[sig] = route
	m.mu.Unlock()
}

func (m *mockOpenAIServer) counts() (plans, receipts, synths int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.planCalls, m.receiptCalls, m.synthesisCalls
}
