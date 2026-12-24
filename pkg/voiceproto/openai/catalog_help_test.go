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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func TestOpenAICatalog_FilteredSchemaRequestHelpMixedRejectionAndNextTurn(t *testing.T) {
	ctx := context.Background()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var mu sync.Mutex
	var setupTools [][]string
	turn := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"type": "realtime"}})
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
						Tools []wireTool `json:"tools"`
					} `json:"session"`
				}
				if err := json.Unmarshal(mustMarshal(raw), &su); err == nil {
					var names []string
					for _, tool := range su.Session.Tools {
						names = append(names, tool.Name)
					}
					mu.Lock()
					setupTools = append(setupTools, names)
					mu.Unlock()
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
			case "response.create":
				mu.Lock()
				turn++
				cur := turn
				mu.Unlock()
				switch cur {
				case 1:
					// Local request_help(mode="limits").
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "resp_1", "status": "completed",
							"output": []map[string]any{
								{"id": "it_1", "type": "function_call", "call_id": "fc_h1", "name": "request_help", "arguments": `{"mode":"limits"}`},
							},
						},
					})
				case 2:
					// Next turn after request_help succeeds cleanly.
					_ = conn.WriteJSON(map[string]any{"type": "response.output_text.done", "text": "I am here and listening."})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_2", "status": "completed"}})
				case 3:
					// Mixed order A: [request_help, send_agent_message] -> rejected before any op.
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "resp_3", "status": "completed",
							"output": []map[string]any{
								{"id": "it_3a", "type": "function_call", "call_id": "fc_h3", "name": "request_help", "arguments": `{"mode":"capabilities"}`},
								{"id": "it_3b", "type": "function_call", "call_id": "fc_s3", "name": "send_agent_message", "arguments": `{"target_hint":"holly","body":"hi"}`},
							},
						},
					})
				case 4:
					// Mixed order B: [send_agent_message, request_help] -> rejected before any op.
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "resp_4", "status": "completed",
							"output": []map[string]any{
								{"id": "it_4a", "type": "function_call", "call_id": "fc_s4", "name": "send_agent_message", "arguments": `{"target_hint":"holly","body":"hi"}`},
								{"id": "it_4b", "type": "function_call", "call_id": "fc_h4", "name": "request_help", "arguments": `{"mode":"capabilities"}`},
							},
						},
					})
				case 5:
					// Disabled read kind ("projects" when only "replies" allowed) -> ErrReadDisabled.
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "resp_5", "status": "completed",
							"output": []map[string]any{
								{"id": "it_5", "type": "function_call", "call_id": "fc_r5", "name": "read_context", "arguments": `{"facts":[{"kind":"projects"}]}`},
							},
						},
					})
				}
			}
		}
	}))
	defer srv.Close()

	snap := catalog.Resolve(catalog.SessionFacts{
		Revision:                      1,
		Provider:                      "openai",
		RecallEnabled:                 true,
		ProjectCountReadAvailable:     false,
		MemoryEnabled:                 true,
		MemorySnapshotLoaded:          true,
		ProviderSupportsRecall:        true,
		ProviderSupportsMemoryContext: true,
		ProviderSupportsListMemory:    true,
		ProviderSupportsProposeMemory: false, // missing-tool fixture
		ClientSupportsRecall:          true,
		ClientSupportsMemory:          true,
		AuthorizedAgentCount:          1,
	})
	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: func(context.Context) (string, error) { return "test-key", nil },
		RequireTLS:       false,
		TurnTimeout:      5 * time.Second,
		RecallEnabled:    true,
		MemoryEnabled:    true,
		Catalog:          &snap,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// Turn 1: request_help(mode="limits") succeeds.
	plan1, err := adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{RequestID: "r1", UtteranceID: "u1", AudioPCM16: make([]byte, 960), AudioFormat: voiceproto.DefaultAudioFormat()})
	if err != nil || plan1.RequestHelpCall == nil || !plan1.RequestHelpCall.Negative {
		t.Fatalf("Turn 1 request_help failed: plan=%+v err=%v", plan1, err)
	}
	mu.Lock()
	tools1 := setupTools[0]
	mu.Unlock()
	if !slices.Contains(tools1, catalog.RequestHelpToolName) || !slices.Contains(tools1, recall.ToolName) || !slices.Contains(tools1, listMemoryToolName) {
		t.Fatalf("unexpected tools declared: %v", tools1)
	}
	if slices.Contains(tools1, proposeMemoryToolName) {
		t.Fatalf("propose_memory must be omitted when ProviderSupportsProposeMemory=false: %v", tools1)
	}

	// Turn 2: next turn after request_help works cleanly.
	plan2, err := adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{RequestID: "r2", UtteranceID: "u2", Transcript: "Are you there?"})
	if err != nil || plan2.Direct == nil || plan2.Direct.Kind != voiceproto.DirectOutcomeAnswer {
		t.Fatalf("Turn 2 after request_help failed: plan=%+v err=%v", plan2, err)
	}

	// Turn 3 & 4: mixed [request_help, send] in either order rejected.
	if _, err := adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{RequestID: "r3", UtteranceID: "u3", Transcript: "help"}); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Fatalf("Turn 3 mixed order A expected ErrInvalidProviderResponse, got %v", err)
	}
	if _, err := adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{RequestID: "r4", UtteranceID: "u4", Transcript: "help"}); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Fatalf("Turn 4 mixed order B expected ErrInvalidProviderResponse, got %v", err)
	}

	// Turn 5: disabled read kind returns voiceproto.ErrReadDisabled.
	if _, err := adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{RequestID: "r5", UtteranceID: "u5", Transcript: "How many projects?"}); !errors.Is(err, voiceproto.ErrReadDisabled) {
		t.Fatalf("Turn 5 disabled kind expected voiceproto.ErrReadDisabled, got %v", err)
	}
}

// TestOpenAI_BDC4B0B0_ThreeTurnReadOnlyRouting exercises the three-turn
// recap -> detail -> exact quote flow (with unrelated D in between) through
// the OpenAI adapter fake, asserting zero dispatches and zero agent re-asks.
func TestOpenAI_BDC4B0B0_ThreeTurnReadOnlyRouting(t *testing.T) {
	ctx := context.Background()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	const (
		msgA = "I moved the demo to Friday afternoon."
		msgB = "Two people couldn't vote. I'd like to leave the poll open until noon if we get approval."
		msgC = "Please send over the final slides when they're ready."
		msgD = "Build 42 finished green on the staging branch."
	)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	var mu sync.Mutex
	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"type": "realtime"}})
		awaitingToolOutput := false
		toolFree := false
		curTurn := 0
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
						Tools []wireTool `json:"tools"`
					} `json:"session"`
				}
				if json.Unmarshal(mustMarshal(raw), &su) == nil {
					toolFree = len(su.Session.Tools) == 0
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
			case "conversation.item.create":
				var item struct {
					Item struct {
						Type string `json:"type"`
					} `json:"item"`
				}
				if json.Unmarshal(mustMarshal(raw), &item) == nil && item.Item.Type == "function_call_output" {
					awaitingToolOutput = true
				}
			case "response.create":
				if toolFree {
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "transcript": "Builder said " + msgD})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_synth", "status": "completed"}})
					continue
				}
				if awaitingToolOutput {
					awaitingToolOutput = false
					reply := "Holly said " + msgB
					if curTurn == 1 {
						reply = "Holly said " + msgA + " " + msgB + " " + msgC
					}
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "transcript": reply})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_ans", "status": "completed"}})
					continue
				}
				mu.Lock()
				turn++
				curTurn = turn
				mu.Unlock()
				switch curTurn {
				case 1:
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "r1", "status": "completed",
							"output": []map[string]any{
								{"id": "i1", "type": "function_call", "call_id": "fc_t1", "name": "read_context", "arguments": `{"facts":[{"kind":"replies","target_hint":"holly","limit":3}]}`},
							},
						},
					})
				case 2:
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "r2", "status": "completed",
							"output": []map[string]any{
								{"id": "i2", "type": "function_call", "call_id": "fc_t2", "name": "read_context", "arguments": `{"facts":[{"kind":"replies","target_hint":"holly","limit":1}]}`},
							},
						},
					})
				case 3:
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "r3", "status": "completed",
							"output": []map[string]any{
								{"id": "i3", "type": "function_call", "call_id": "fc_t3", "name": "read_context", "arguments": `{"facts":[{"kind":"replies","exact":true}]}`},
							},
						},
					})
				}
			}
		}
	}))
	defer srv.Close()

	snap := catalog.Resolve(catalog.SessionFacts{
		Revision:               1,
		Provider:               "openai",
		RecallEnabled:          true,
		ProviderSupportsRecall: true,
		ClientSupportsRecall:   true,
		AuthorizedAgentCount:   1,
	})
	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: func(context.Context) (string, error) { return "test-key", nil },
		RequireTLS:       false,
		TurnTimeout:      5 * time.Second,
		RecallEnabled:    true,
		Catalog:          &snap,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{
		{AgentID: "holly", Project: "scion", DisplayName: "Holly", Allowed: true},
	})
	readCount := 0
	rec := &openaiBDCRecaller{
		readFn: func(q recall.Query) (recall.Facts, error) {
			readCount++
			if q.Exact && q.SourceRef != nil && q.SourceRef.MessageID == "msg-B" {
				return recall.Facts{
					Status: recall.StatusOK, AsOf: now,
					Facts: []recall.Fact{{
						Ref: "fB", Kind: recall.FactReply, Speaker: "holly", Project: "scion",
						RecordedAt: now.Add(-2 * time.Minute), QuotedText: msgB,
						Mentions:  recall.ExtractMentions(msgB),
						MessageID: "msg-B", AgentID: "holly", Verified: true,
					}},
					KnownNames: []string{"holly", "scion"},
				}, nil
			}
			if readCount == 1 {
				return recall.Facts{
					Status: recall.StatusOK, AsOf: now,
					Facts: []recall.Fact{
						{Ref: "fA", Kind: recall.FactReply, Speaker: "holly", Project: "scion", RecordedAt: now.Add(-3 * time.Minute), QuotedText: msgA, Mentions: recall.ExtractMentions(msgA), MessageID: "msg-A", AgentID: "holly", Verified: true},
						{Ref: "fB", Kind: recall.FactReply, Speaker: "holly", Project: "scion", RecordedAt: now.Add(-2 * time.Minute), QuotedText: msgB, Mentions: recall.ExtractMentions(msgB), MessageID: "msg-B", AgentID: "holly", Verified: true},
						{Ref: "fC", Kind: recall.FactReply, Speaker: "holly", Project: "scion", RecordedAt: now.Add(-1 * time.Minute), QuotedText: msgC, Mentions: recall.ExtractMentions(msgC), MessageID: "msg-C", AgentID: "holly", Verified: true},
					},
					KnownNames: []string{"holly", "scion"},
				}, nil
			}
			return recall.Facts{
				Status: recall.StatusOK, AsOf: now,
				Facts: []recall.Fact{{
					Ref: "fB", Kind: recall.FactReply, Speaker: "holly", Project: "scion",
					RecordedAt: now.Add(-2 * time.Minute), QuotedText: msgB,
					Mentions:  recall.ExtractMentions(msgB),
					MessageID: "msg-B", AgentID: "holly", Verified: true,
				}},
				KnownNames: []string{"holly", "scion"},
			}, nil
		},
	}

	sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
		SessionID:       "vs_oai_bdc",
		FeedCorrelation: true,
		RecallAllowed:   true,
	})
	sess.SetRecall(rec, true)
	ready, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDirectAnswers, voiceproto.CapabilityRecall, voiceproto.CapabilityRecallFocusV1},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_ = sess.DrainOutboundOrdered()

	runTurn := func(uid, transcript string) []voiceproto.Message {
		if err := sess.HandleInputStart(voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
			Epoch: ready.Epoch, UtteranceID: uid, StreamID: 1,
			Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		}, "req_"+uid, transcript); err != nil {
			t.Fatalf("HandleInputStart %s: %v", uid, err)
		}
		if err := sess.HandleInputEnd(ctx, voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
			Epoch: ready.Epoch, UtteranceID: uid, StreamID: 1,
			Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		}); err != nil {
			t.Fatalf("HandleInputEnd %s: %v", uid, err)
		}
		var out []voiceproto.Message
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Message != nil {
				out = append(out, it.Message)
			}
		}
		return out
	}

	// Turn 1: Recap.
	_ = runTurn("u_t1", "Catch me up on Holly's last three messages.")
	// Turn 2: Hands-free topic detail follow-up (no tap).
	_ = runTurn("u_t2", "What's going on with the poll?")
	// Deliver unrelated D between Turn 2 and Turn 3.
	_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
		MessageID: "msg-D", Sender: "builder", Project: "scion", Summary: msgD, FrameCount: 2,
	})
	_ = sess.DrainOutboundOrdered()
	// Turn 3: Exact quote binds to focused B (msg-B), NOT unrelated D.
	msgs3 := runTurn("u_t3", "What exactly did she say?")

	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches/re-asks across 3-turn flow, got %d", len(disp.SentDMs()))
	}
	sawB := false
	for _, m := range msgs3 {
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
			if strings.Contains(c.Text, msgB) {
				sawB = true
			}
			if strings.Contains(c.Text, msgD) {
				t.Fatalf("Turn 3 exact quote leaked unrelated D: %q", c.Text)
			}
		}
	}
	if !sawB {
		t.Fatalf("Turn 3 exact quote did not quote original B verbatim: %+v", msgs3)
	}
}

type openaiBDCRecaller struct {
	readFn func(q recall.Query) (recall.Facts, error)
}

func (r *openaiBDCRecaller) Read(_ context.Context, q recall.Query) (recall.Facts, error) {
	return r.readFn(q)
}

func (r *openaiBDCRecaller) CheckAccess(_ context.Context, _ []recall.Fact) (bool, error) {
	return true, nil
}
