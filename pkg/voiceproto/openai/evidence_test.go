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
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

// openaiEvidenceMockServer is an offline OpenAI Realtime GA mock that emits
// scripted conversation.item.input_audio_transcription.delta/.completed events
// per providertest.EvidenceScript and captures session.update / user prompts
// for hygiene verification (design §2.2, §6.2).
type openaiEvidenceMockServer struct {
	mu                      sync.Mutex
	script                  providertest.EvidenceScript
	toolTarget              string
	toolProject             string
	toolBody                string
	sawTranscriptionModel   string
	promptCapture           *providertest.PromptCapture
	respSeq                 int
	itemSeq                 int
}

func startOpenAIEvidenceMockServer(t *testing.T, script providertest.EvidenceScript, target, project, body string) (*openaiEvidenceMockServer, string) {
	t.Helper()
	ms := &openaiEvidenceMockServer{
		script:        script,
		toolTarget:    target,
		toolProject:   project,
		toolBody:      body,
		promptCapture: &providertest.PromptCapture{},
	}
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

		var awaitingReceiptCreate bool
		var committedItemID string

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
						Instructions string `json:"instructions"`
						Audio        *struct {
							Input *struct {
								Transcription *audioInputTranscription `json:"transcription"`
							} `json:"input"`
						} `json:"audio"`
					} `json:"session"`
				}
				if err := json.Unmarshal(mustMarshal(raw), &su); err == nil {
					if su.Session.Instructions != "" {
						ms.promptCapture.RecordSystemInstruction(su.Session.Instructions)
					}
					if su.Session.Audio != nil && su.Session.Audio.Input != nil && su.Session.Audio.Input.Transcription != nil {
						ms.mu.Lock()
						ms.sawTranscriptionModel = su.Session.Audio.Input.Transcription.Model
						ms.mu.Unlock()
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
				ms.mu.Lock()
				ms.itemSeq++
				itemID := ms.script.ItemID
				if itemID == "" {
					itemID = fmt.Sprintf("item_ev_%04d", ms.itemSeq)
				}
				committedItemID = itemID
				sc := ms.script
				ms.mu.Unlock()

				_ = conn.WriteJSON(map[string]any{
					"type":    "input_audio_buffer.committed",
					"item_id": committedItemID,
				})

				switch sc.Mode {
				case providertest.EvidenceBeforeTool:
					if sc.PartialText != "" {
						_ = conn.WriteJSON(map[string]any{
							"type":    "conversation.item.input_audio_transcription.delta",
							"item_id": committedItemID,
							"delta":   sc.PartialText,
						})
					}
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    committedItemID,
						"transcript": sc.Text,
					})
				case providertest.EvidencePartialOnly:
					partial := sc.PartialText
					if partial == "" {
						partial = sc.Text
					}
					_ = conn.WriteJSON(map[string]any{
						"type":    "conversation.item.input_audio_transcription.delta",
						"item_id": committedItemID,
						"delta":   partial,
					})
				case providertest.EvidenceWrongItem:
					wrongID := sc.WrongItemID
					if wrongID == "" {
						wrongID = "item_wrong_turn"
					}
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    wrongID,
						"transcript": sc.Text,
					})
				case providertest.EvidenceConflicting:
					conflict := sc.ConflictText
					if conflict == "" {
						conflict = "Tell Deploy in Atlas the test failed"
					}
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    committedItemID,
						"transcript": sc.Text,
					})
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    committedItemID,
						"transcript": conflict,
					})
				}

			case "conversation.item.create":
				var ci conversationItemCreateEvent
				if err := json.Unmarshal(mustMarshal(raw), &ci); err == nil {
					if ci.Item.Type == "function_call_output" {
						awaitingReceiptCreate = true
					} else if ci.Item.Role == "user" {
						for _, c := range ci.Item.Content {
							if c.Text != "" {
								ms.promptCapture.RecordUserPart(c.Text)
							}
						}
					}
				}

			case "response.create":
				ms.mu.Lock()
				ms.respSeq++
				respID := fmt.Sprintf("resp_ev_%04d", ms.respSeq)
				sc := ms.script
				ms.mu.Unlock()

				if awaitingReceiptCreate {
					awaitingReceiptCreate = false
					pcm := makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2)
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": respID, "delta": "Sent to " + ms.toolTarget + " in project " + ms.toolProject + "."})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}

				callID := fmt.Sprintf("call_ev_%d", ms.respSeq)
				argsJSON := fmt.Sprintf(`{"target_hint":%q,"project_hint":%q,"body":%q}`, ms.toolTarget, ms.toolProject, ms.toolBody)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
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

				switch sc.Mode {
				case providertest.EvidenceAfterToolInDeadline:
					if sc.Delay > 0 {
						time.Sleep(sc.Delay)
					}
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    committedItemID,
						"transcript": sc.Text,
					})
				case providertest.EvidenceAfterDeadline:
					delay := sc.Delay
					if delay <= 0 {
						delay = 120 * time.Millisecond
					}
					time.Sleep(delay)
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    committedItemID,
						"transcript": sc.Text,
					})
				case providertest.EvidenceAfterCancel:
					time.Sleep(250 * time.Millisecond)
					_ = conn.WriteJSON(map[string]any{
						"type":       "conversation.item.input_audio_transcription.completed",
						"item_id":    committedItemID,
						"transcript": sc.Text,
					})
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return ms, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func TestOpenAIEvidencePrototype_CollectionModesWrongItemAndSealing(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x11223344, voiceproto.DefaultAudioFormat(), 4)

	t.Run("before_tool_and_session_update_transcription", func(t *testing.T) {
		ms, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
			Text:        "Tell Build in Atlas the test passed",
			PartialText: "Tell Build ",
			Mode:        providertest.EvidenceBeforeTool,
		}, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			EvidenceWaitTimeout: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u1", RequestID: "r1", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		ms.mu.Lock()
		model := ms.sawTranscriptionModel
		ms.mu.Unlock()
		if model != DefaultInputTranscriptionModel {
			t.Fatalf("session.update audio.input.transcription.model = %q, want %q", model, DefaultInputTranscriptionModel)
		}
		if plan.Evidence == nil || !plan.Evidence.Final || plan.Evidence.Text != "Tell Build in Atlas the test passed" {
			t.Fatalf("Evidence = %+v, want final grounded transcript", plan.Evidence)
		}
		if plan.Evidence.ItemID == "" {
			t.Fatal("expected non-empty committed ItemID on OpenAI evidence")
		}
		ms.promptCapture.AssertPromptHygiene(t, "canary-zebra")
	})

	t.Run("after_tool_in_deadline", func(t *testing.T) {
		_, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
			Text:  "Tell Build in Atlas the test passed",
			Mode:  providertest.EvidenceAfterToolInDeadline,
			Delay: 15 * time.Millisecond,
		}, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			EvidenceWaitTimeout: 150 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u2", RequestID: "r2", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || !plan.Evidence.Final || plan.Evidence.Text != "Tell Build in Atlas the test passed" {
			t.Fatalf("Evidence = %+v, want final transcript after drain", plan.Evidence)
		}
		if plan.Evidence.ProposalToFinalWait <= 0 {
			t.Fatalf("ProposalToFinalWait = %v, want > 0", plan.Evidence.ProposalToFinalWait)
		}
	})

	t.Run("wrong_item_dropped_and_counted", func(t *testing.T) {
		_, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
			Text:        "Tell Build in Atlas the test passed",
			Mode:        providertest.EvidenceWrongItem,
			ItemID:      "item_committed_1",
			WrongItemID: "item_other_turn_99",
		}, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			EvidenceWaitTimeout: 30 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u3", RequestID: "r3", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || plan.Evidence.Final || plan.Evidence.Dropped.WrongItem != 1 {
			t.Fatalf("Evidence = %+v, want Final=false and Dropped.WrongItem=1", plan.Evidence)
		}
	})

	t.Run("after_deadline_seals_without_final", func(t *testing.T) {
		_, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
			Text:  "Tell Build in Atlas the test passed",
			Mode:  providertest.EvidenceAfterDeadline,
			Delay: 120 * time.Millisecond,
		}, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			EvidenceWaitTimeout: 30 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u4", RequestID: "r4", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || plan.Evidence.Final {
			t.Fatalf("Evidence = %+v, want Final=false after deadline", plan.Evidence)
		}
	})

	t.Run("partial_only_never_promoted_to_final", func(t *testing.T) {
		_, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
			PartialText: "Tell Build...",
			Mode:        providertest.EvidencePartialOnly,
		}, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			EvidenceWaitTimeout: 30 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u5", RequestID: "r5", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || plan.Evidence.Final {
			t.Fatalf("Evidence = %+v, partial-only MUST NOT promote to Final", plan.Evidence)
		}
	})

	t.Run("after_cancel_returns_context_canceled", func(t *testing.T) {
		_, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
			Text: "Tell Build in Atlas the test passed",
			Mode: providertest.EvidenceAfterCancel,
		}, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			EvidenceWaitTimeout: 500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		_, err = adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{
			UtteranceID: "u6", RequestID: "r6", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err == nil {
			t.Fatal("expected context error when canceled during drain")
		}
	})

	t.Run("conflicting_finals_flagged", func(t *testing.T) {
		_, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
			Text:         "Tell Build in Atlas the test passed",
			ConflictText: "Tell Deploy in Atlas the test failed",
			Mode:         providertest.EvidenceConflicting,
		}, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			EvidenceWaitTimeout: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u7", RequestID: "r7", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || !plan.Evidence.Conflicting || plan.Evidence.Final {
			t.Fatalf("Evidence = %+v, want Conflicting=true Final=false", plan.Evidence)
		}
	})
}

func TestOpenAIPairedAB_BuildInAtlas_GuardedContract(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}

	runCase := func(t *testing.T, autoTurns bool, script providertest.EvidenceScript) (*voiceproto.SimDispatcher, *voiceproto.SealedEvidence, *providertest.PromptCapture) {
		t.Helper()
		ms, wsURL := startOpenAIEvidenceMockServer(t, script, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:         wsURL,
			CredentialLookup:    StaticCredentialLookup("test-key"),
			Directory:           dir,
			EvidenceWaitTimeout: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		disp := voiceproto.NewSimDispatcher(dir)
		var observed *voiceproto.SealedEvidence
		var observedTextCopy string
		sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
			SessionID: "vs_openai_ab",
			EvidenceObserver: func(_ voiceproto.EvidenceTurnKey, sealed *voiceproto.SealedEvidence) {
				cp := *sealed
				observed = &cp
				observedTextCopy = sealed.Text
			},
		})
		sess.SetAutoTurnsAllowed(autoTurns)
		var caps []string
		if autoTurns {
			caps = []string{voiceproto.CapabilityAutoTurns}
		}
		ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: caps,
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		if err := sess.HandleInputStart(voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u_ab", StreamID: 1, Trigger: voiceproto.TriggerToggle, Audio: voiceproto.DefaultAudioFormat(),
		}, "req_ab", ""); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}
		pcm := makeDeterministicPCM(0xAABBCCDD, voiceproto.DefaultAudioFormat(), 2)
		bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
		for i := range 2 {
			if err := sess.HandleInputFrame(voiceproto.AudioFrame{
				Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
				StreamID: 1, Epoch: ready.Epoch, Sequence: uint64(i),
				Payload: pcm[i*bpf : (i+1)*bpf],
			}); err != nil {
				t.Fatalf("HandleInputFrame: %v", err)
			}
		}
		if _, err := sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u_ab", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndEOF,
		}); err != nil {
			t.Fatalf("AdmitCommit: %v", err)
		}
		sess.RunQueuedTurns(context.Background(), nil, nil)
		if observed != nil {
			observed.Text = observedTextCopy
		}
		return disp, observed, ms.promptCapture
	}

	for _, autoTurns := range []bool{false, true} {
		label := "autoTurns_false"
		if autoTurns {
			label = "autoTurns_true"
		}
		t.Run("CaseA_Grounded_"+label, func(t *testing.T) {
			disp, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Text: "Tell Build in Atlas the test passed",
				Mode: providertest.EvidenceBeforeTool,
			})
			if ev == nil || !ev.Final || ev.Text != "Tell Build in Atlas the test passed" {
				t.Fatalf("Session did not observe final grounded evidence: %+v", ev)
			}
			if got := disp.DispatchCalls("req_ab"); got != 1 {
				t.Fatalf("DispatchCalls = %d, want 1", got)
			}
			dms := disp.SentDMs()
			if len(dms) != 1 || dms[0].Recipient != "build" || dms[0].Body != "the test passed" {
				t.Fatalf("SentDMs = %+v, want 1 DM to build with body 'the test passed'", dms)
			}
			pc.AssertPromptHygiene(t, "canary-zebra")
		})

		t.Run("CaseB_Unsupported_"+label, func(t *testing.T) {
			_, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Text: "what a nice day",
				Mode: providertest.EvidenceBeforeTool,
			})
			if ev == nil || !ev.Final || ev.Text != "what a nice day" {
				t.Fatalf("Session did not observe unrelated evidence: %+v", ev)
			}
			pc.AssertPromptHygiene(t, "canary-zebra")
			t.Skip("G3a: awaiting Session.guardedSend enforcement (ptone/scion#12555); expected 0 dispatches and no guessed recipient")
		})

		t.Run("CaseB_NoEvidence_"+label, func(t *testing.T) {
			_, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Mode: providertest.EvidenceNever,
			})
			if ev == nil || ev.Final {
				t.Fatalf("expected non-final missing evidence, got %+v", ev)
			}
			pc.AssertPromptHygiene(t, "canary-zebra")
			t.Skip("G3a: awaiting Session.guardedSend enforcement (ptone/scion#12555); expected 0 dispatches when evidence is missing")
		})
	}
}
