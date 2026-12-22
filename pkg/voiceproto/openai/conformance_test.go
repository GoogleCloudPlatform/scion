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
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

func makeDeterministicPCM(tag uint32, format voiceproto.AudioFormat, frames int) []byte {
	bpf := format.BytesPerFrame()
	buf := make([]byte, bpf*frames)
	for i := range frames {
		binary.BigEndian.PutUint32(buf[i*bpf:], tag)
		binary.BigEndian.PutUint32(buf[i*bpf+4:], uint32(i+1))
	}
	return buf
}

type realtimeTurnRecord struct {
	audio             bytes.Buffer
	commits           int
	planCreates       int
	receiptOutputs    int
	receiptCreates    int
	dispatchedCallIDs []string
}

type realtimeServer struct {
	mu               sync.Mutex
	turns            []*realtimeTurnRecord
	cur              *realtimeTurnRecord
	malformed        []string
	authHeaders      []string
	betaHeaders      []string
	modelQueries     []string
	sessionUpdates   int
	toolCallsEmitted int
	respSeq          int
	itemSeq          int
	evidenceScript   *providertest.EvidenceScript
	promptCapture    *providertest.PromptCapture
}

func (s *realtimeServer) setEvidence(script providertest.EvidenceScript) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := script
	s.evidenceScript = &cp
}

func (s *realtimeServer) fail(msg string) {
	s.malformed = append(s.malformed, msg)
}

func startRealtimeServer(t *testing.T) (*realtimeServer, string) {
	t.Helper()
	rs := &realtimeServer{promptCapture: &providertest.PromptCapture{}}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.authHeaders = append(rs.authHeaders, r.Header.Get("Authorization"))
		if beta := r.Header.Get("OpenAI-Beta"); beta != "" {
			rs.betaHeaders = append(rs.betaHeaders, beta)
		}
		rs.modelQueries = append(rs.modelQueries, r.URL.Query().Get("model"))
		rs.mu.Unlock()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		// GA handshake starts with server-sent session.created.
		if err := conn.WriteJSON(map[string]any{
			"type":    "session.created",
			"session": map[string]any{"type": "realtime"},
		}); err != nil {
			return
		}

		var awaitingReceiptCreate bool
		var lastCallID string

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
						Type             string   `json:"type"`
						Instructions     string   `json:"instructions"`
						OutputModalities []string `json:"output_modalities"`
						Audio            *struct {
							Input *struct {
								Format        *audioFormatSpec         `json:"format"`
								Transcription *audioInputTranscription `json:"transcription"`
								TurnDetection json.RawMessage          `json:"turn_detection"`
							} `json:"input"`
						} `json:"audio"`
					} `json:"session"`
				}
				if err := json.Unmarshal(mustMarshal(raw), &su); err != nil {
					return
				}
				if su.Session.Instructions != "" {
					rs.promptCapture.RecordSystemInstruction(su.Session.Instructions)
				}
				rs.mu.Lock()
				rs.sessionUpdates++
				if su.Session.Type != "realtime" {
					rs.fail(fmt.Sprintf("session.type = %q, want realtime", su.Session.Type))
				}
				if su.Session.Audio == nil || su.Session.Audio.Input == nil {
					rs.fail("session.update missing audio.input")
				} else {
					if td := bytes.TrimSpace(su.Session.Audio.Input.TurnDetection); !bytes.Equal(td, []byte("null")) {
						rs.fail(fmt.Sprintf("session.update turn_detection = %s, want null", string(td)))
					}
					if su.Session.Audio.Input.Format == nil || su.Session.Audio.Input.Format.Type != "audio/pcm" || su.Session.Audio.Input.Format.Rate != 24000 {
						rs.fail("session.update audio.input.format must be audio/pcm 24000")
					}
				}
				rs.mu.Unlock()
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

			case "input_audio_buffer.append":
				var ap inputAudioAppendEvent
				_ = json.Unmarshal(mustMarshal(raw), &ap)
				dec, err := base64.StdEncoding.DecodeString(ap.Audio)
				rs.mu.Lock()
				if err != nil {
					rs.fail("invalid base64 in input_audio_buffer.append")
				}
				if rs.cur == nil {
					rs.cur = &realtimeTurnRecord{}
					rs.turns = append(rs.turns, rs.cur)
				}
				rs.cur.audio.Write(dec)
				rs.mu.Unlock()

			case "input_audio_buffer.commit":
				rs.mu.Lock()
				if rs.cur == nil {
					rs.fail("input_audio_buffer.commit without audio")
					rs.mu.Unlock()
					continue
				}
				rs.cur.commits++
				rs.itemSeq++
				itemID := fmt.Sprintf("item_turn_%04d", rs.itemSeq)
				evScript := rs.evidenceScript
				rs.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": itemID})
				if evScript != nil && evScript.Mode == providertest.EvidenceBeforeTool {
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    itemID,
						"transcript": evScript.Text,
					})
				}

			case "conversation.item.create":
				var ci conversationItemCreateEvent
				_ = json.Unmarshal(mustMarshal(raw), &ci)
				if ci.Item.Type == "function_call_output" {
					rs.mu.Lock()
					if ci.Item.CallID != lastCallID {
						rs.fail(fmt.Sprintf("function_call_output call_id %q != %q", ci.Item.CallID, lastCallID))
					}
					if len(rs.turns) > 0 {
						rs.turns[len(rs.turns)-1].receiptOutputs++
					}
					rs.mu.Unlock()
					awaitingReceiptCreate = true
				}

			case "response.create":
				var rc responseCreateEvent
				_ = json.Unmarshal(mustMarshal(raw), &rc)
				rs.mu.Lock()
				rs.respSeq++
				respID := fmt.Sprintf("resp_%04d", rs.respSeq)
				if awaitingReceiptCreate {
					awaitingReceiptCreate = false
					if len(rc.Response.Tools) != 0 || rc.Response.ToolChoice != "none" {
						rs.fail("receipt response.create must disable tools")
					}
					if len(rs.turns) > 0 {
						rs.turns[len(rs.turns)-1].receiptCreates++
					}
					rs.mu.Unlock()

					pcm := makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2)
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": respID, "delta": "Sent."})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}

				if len(rc.Response.OutputModalities) != 1 || rc.Response.OutputModalities[0] != "text" {
					rs.fail(fmt.Sprintf("planning response.create output_modalities = %v, want [text]", rc.Response.OutputModalities))
				}
				if rs.cur == nil {
					rs.fail("planning response.create without committed audio")
					rs.mu.Unlock()
					continue
				}
				rs.cur.planCreates++
				gotPCM := rs.cur.audio.Bytes()
				tag, _ := providertest.TagOf(gotPCM)
				target, project, known := providertest.Target(tag)
				if !known {
					rs.fail("audio turn carried no known turn tag")
					target = "unknown"
				}
				rs.toolCallsEmitted++
				callID := fmt.Sprintf("call_%s_%d", target, rs.toolCallsEmitted)
				lastCallID = callID
				rs.cur.dispatchedCallIDs = append(rs.cur.dispatchedCallIDs, callID)
				rs.cur = nil
				rs.mu.Unlock()

				argsJSON := fmt.Sprintf(`{"target_hint":%q,"project_hint":%q,"body":"routed from audio"}`, target, project)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_item.added",
					"response_id": respID,
					"item": map[string]any{
						"id":      "item_" + callID,
						"type":    "function_call",
						"call_id": callID,
						"name":    sendAgentMessageToolName,
					},
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.function_call_arguments.delta",
					"response_id": respID,
					"item_id":     "item_" + callID,
					"call_id":     callID,
					"delta":       argsJSON[:len(argsJSON)/2],
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.function_call_arguments.delta",
					"response_id": respID,
					"item_id":     "item_" + callID,
					"call_id":     callID,
					"delta":       argsJSON[len(argsJSON)/2:],
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.function_call_arguments.done",
					"response_id": respID,
					"item_id":     "item_" + callID,
					"call_id":     callID,
					"name":        sendAgentMessageToolName,
					"arguments":   argsJSON,
				})
				_ = conn.WriteJSON(map[string]any{
					"type": "response.done",
					"response": map[string]any{
						"id":     respID,
						"status": "completed",
						"output": []map[string]any{{
							"id":        "item_" + callID,
							"type":      "function_call",
							"call_id":   callID,
							"name":      sendAgentMessageToolName,
							"arguments": argsJSON,
						}},
					},
				})
			}
		}
	}))
	t.Cleanup(srv.Close)
	return rs, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (s *realtimeServer) verify(t *testing.T, wantTurns int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.malformed {
		t.Errorf("upstream protocol violation: %s", m)
	}
	if len(s.betaHeaders) > 0 {
		t.Errorf("unexpected legacy OpenAI-Beta header(s): %v", s.betaHeaders)
	}
	for _, ah := range s.authHeaders {
		if ah != "Bearer test-key" {
			t.Errorf("Authorization header = %q, want %q", ah, "Bearer test-key")
		}
	}
	for _, mq := range s.modelQueries {
		if mq != DefaultModel {
			t.Errorf("model query = %q, want %q", mq, DefaultModel)
		}
	}
	if len(s.turns) != wantTurns {
		t.Fatalf("audio turns = %d, want %d (one per committed utterance)", len(s.turns), wantTurns)
	}
	for i, turn := range s.turns {
		if turn.commits != 1 || turn.planCreates != 1 {
			t.Errorf("turn %d: commits=%d planCreates=%d, want 1 each", i, turn.commits, turn.planCreates)
		}
		if turn.receiptOutputs != 1 || turn.receiptCreates != 1 {
			t.Errorf("turn %d: receiptOutputs=%d receiptCreates=%d, want 1 each", i, turn.receiptOutputs, turn.receiptCreates)
		}
		tag, _ := providertest.TagOf(turn.audio.Bytes())
		if want := providertest.UtteranceAudio(tag, turn.audio.Len()/voiceproto.DefaultAudioFormat().BytesPerFrame()); !bytes.Equal(turn.audio.Bytes(), want) {
			t.Errorf("turn %d audio is not exactly one turn's utterance (mixed or truncated)", i)
		}
	}
	if len(s.turns) >= 2 {
		t1, _ := providertest.TagOf(s.turns[0].audio.Bytes())
		t2, _ := providertest.TagOf(s.turns[1].audio.Bytes())
		if t1 == t2 {
			t.Errorf("first two turns carry the same turn tag %#x", t1)
		}
	}
	t.Logf("openai conformance metrics: browser_commits=%d actual_dispatches=%d", wantTurns, s.toolCallsEmitted)
}

// TestProviderConformance_OpenAI runs the shared provider suite against the
// real OpenAI Realtime GA adapter over a local fake WebSocket (zero network,
// zero credentials).
func TestProviderConformance_OpenAI(t *testing.T) {
	providertest.ProviderConformance(t, func(t *testing.T) providertest.Subject {
		rs, wsURL := startRealtimeServer(t)
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        providertest.Directory(),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		return providertest.Subject{
			Provider:          adapter,
			VerifyTurns:       rs.verify,
			ConfigureEvidence: rs.setEvidence,
			PromptCapture:     rs.promptCapture,
		}
	})
}
