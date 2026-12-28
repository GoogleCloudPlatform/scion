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
	"errors"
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
	mu                    sync.Mutex
	script                providertest.EvidenceScript
	toolTarget            string
	toolProject           string
	toolBody              string
	sawTranscriptionModel string
	promptCapture         *providertest.PromptCapture
	respSeq               int
	itemSeq               int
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
		audioSeen := false
		askedText := ""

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
				audioSeen = true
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
								askedText = c.Text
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

				if !audioSeen && !awaitingReceiptCreate {
					// Isolated synthesis connection: speak (and report) the text asked for.
					pcm := makeDeterministicPCM(0xBEEF0001, voiceproto.DefaultAudioFormat(), 3)
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": respID, "transcript": askedText})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}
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

type openaiTestDraftSink struct {
	dst      *[]voiceproto.DraftProposal
	consumed map[string]bool
}

func (s *openaiTestDraftSink) CreateDraft(_ context.Context, proposal voiceproto.DraftProposal) (string, error) {
	*s.dst = append(*s.dst, proposal)
	return fmt.Sprintf("draft_%d", len(*s.dst)), nil
}

func (s *openaiTestDraftSink) ConsumeDraft(_ context.Context, sessionID, requestID string, ref voiceproto.DraftRef, pinnedAgentID, pinnedFingerprint, body string) (voiceproto.ConsumedDraft, error) {
	if s.consumed == nil {
		s.consumed = make(map[string]bool)
	}
	if s.consumed[ref.DraftID] {
		return voiceproto.ConsumedDraft{}, fmt.Errorf("draft %q already consumed", ref.DraftID)
	}
	for i, p := range *s.dst {
		if fmt.Sprintf("draft_%d", i+1) == ref.DraftID &&
			p.SessionID == sessionID &&
			ref.SessionID == sessionID &&
			ref.RequestID == requestID &&
			ref.Revision == 1 &&
			p.Target.AgentID == pinnedAgentID &&
			p.Target.Fingerprint == pinnedFingerprint &&
			p.Body == body {
			s.consumed[ref.DraftID] = true
			return voiceproto.ConsumedDraft{
				DraftID:           ref.DraftID,
				Revision:          1,
				Body:              p.Body,
				PinnedAgentID:     p.Target.AgentID,
				PinnedFingerprint: p.Target.Fingerprint,
			}, nil
		}
	}
	return voiceproto.ConsumedDraft{}, fmt.Errorf("invalid draft ref %q", ref.DraftID)
}

func (s *openaiTestDraftSink) SettleDraft(_ context.Context, _ string, _ voiceproto.DraftRef, _ voiceproto.DraftOutcome, _ *voiceproto.DispatchReceipt, _ string) {
}

func TestOpenAIPairedAB_BuildInAtlas_GuardedContract(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}

	runCase := func(t *testing.T, autoTurns bool, script providertest.EvidenceScript) (*voiceproto.Session, uint64, *voiceproto.SimDispatcher, *[]voiceproto.DraftProposal, *voiceproto.SealedEvidence, *providertest.PromptCapture) {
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
		var drafts []voiceproto.DraftProposal
		var observed *voiceproto.SealedEvidence
		var observedTextCopy string
		sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
			SessionID:            "vs_openai_ab",
			EnforcePreSendGround: true,
			DraftSink:            &openaiTestDraftSink{dst: &drafts},
			Directory:            dir,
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
		return sess, ready.Epoch, disp, &drafts, observed, ms.promptCapture
	}

	assertNoRecipientLeaked := func(t *testing.T, msgs []voiceproto.Message) {
		t.Helper()
		for _, m := range msgs {
			raw, _ := json.Marshal(m)
			lower := strings.ToLower(string(raw))
			for _, forbidden := range []string{"build", "atlas", "canary-zebra"} {
				if strings.Contains(lower, forbidden) {
					t.Fatalf("outbound frame leaked forbidden name %q: %s", forbidden, string(raw))
				}
			}
		}
	}

	for _, autoTurns := range []bool{false, true} {
		label := "autoTurns_false"
		if autoTurns {
			label = "autoTurns_true"
		}
		t.Run("CaseA_GroundedDraftThenConfirm_"+label, func(t *testing.T) {
			sess, epoch, disp, drafts, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Text: "Tell Build in Atlas the test passed",
				Mode: providertest.EvidenceBeforeTool,
			})
			if ev == nil || !ev.Final || ev.Text != "Tell Build in Atlas the test passed" {
				t.Fatalf("Session did not observe final grounded evidence: %+v", ev)
			}
			// Draft-confirm-only (amendment 1): clear grounded speech creates 1
			// Draft via DraftSink and 0 automatic dispatches.
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("speech dispatched (calls=%d dms=%d), want 0 (draft-confirm-only)", got, len(disp.SentDMs()))
			}
			if len(*drafts) != 1 || (*drafts)[0].Target.AgentID != "build" || (*drafts)[0].Body != "the test passed" {
				t.Fatalf("drafts = %+v, want 1 draft to build with body 'the test passed'", *drafts)
			}
			p := (*drafts)[0]
			confirmIn, err := voiceproto.NewDraftConfirmedSendInput(voiceproto.DraftConfirmedSendRequest{
				TurnEpoch: epoch,
				RequestID: "req_ab_confirm",
				ActionID:  "act_ab_confirm",
				DraftRef: voiceproto.DraftRef{
					DraftID:   "draft_1",
					SessionID: "vs_openai_ab",
					RequestID: "req_ab_confirm",
					Revision:  1,
				},
				PinnedAgentID:     p.Target.AgentID,
				PinnedFingerprint: p.Target.Fingerprint,
				Body:              p.Body,
			})
			if err != nil {
				t.Fatalf("NewDraftConfirmedSendInput: %v", err)
			}
			out, err := sess.GuardedSend(context.Background(), confirmIn)
			if err != nil || out.Kind != voiceproto.SendOutcomeDispatched {
				t.Fatalf("draft_confirmed send failed: out=%+v err=%v", out, err)
			}
			dms := disp.SentDMs()
			if len(dms) != 1 || dms[0].Recipient != "build" || dms[0].Body != "the test passed" {
				t.Fatalf("SentDMs = %+v, want 1 DM to build with body 'the test passed'", dms)
			}
			pc.AssertPromptHygiene(t, "canary-zebra")
		})

		t.Run("Punctuation_Pairs_"+label, func(t *testing.T) {
			// Recognition: a clear request is drafted with or without a
			// terminal "?". Never an automatic dispatch.
			for _, text := range []string{
				"Tell Build in Atlas the test passed",
				"Tell Build in Atlas the test passed?",
				"Could you tell Build in Atlas the test passed",
				"Could you tell Build in Atlas the test passed?",
				"Please tell Build in Atlas the test passed?",
			} {
				_, _, disp, drafts, ev, _ := runCase(t, autoTurns, providertest.EvidenceScript{
					Text: text,
					Mode: providertest.EvidenceBeforeTool,
				})
				if ev == nil || !ev.Final {
					t.Fatalf("%q: no final evidence: %+v", text, ev)
				}
				if len(disp.SentDMs()) != 0 || disp.DispatchCalls("req_ab") != 0 {
					t.Fatalf("%q dispatched without confirmation", text)
				}
				if len(*drafts) != 1 || (*drafts)[0].Target.AgentID != "build" || (*drafts)[0].Body != "the test passed" {
					t.Fatalf("%q drafts = %+v, want 1 draft to build", text, *drafts)
				}
			}
			// Genuine questions stay read-only with or without the mark.
			for _, text := range []string{
				"Did you tell Build in Atlas the test passed?",
				"Did you tell Build in Atlas the test passed",
				"What did Build in Atlas say?",
				"Is the build green?",
				"Any pending replies?",
				"Could you tell Build in Atlas what the status is?",
				"?",
			} {
				sess, _, disp, drafts, ev, _ := runCase(t, autoTurns, providertest.EvidenceScript{
					Text: text,
					Mode: providertest.EvidenceBeforeTool,
				})
				if ev == nil || !ev.Final {
					t.Fatalf("%q: no final evidence: %+v", text, ev)
				}
				if len(disp.SentDMs()) != 0 || disp.DispatchCalls("req_ab") != 0 || len(*drafts) != 0 {
					t.Fatalf("%q: dms=%d drafts=%d, want none", text, len(disp.SentDMs()), len(*drafts))
				}
				assertNoRecipientLeaked(t, sess.OutboundMessages())
			}
			// Late evidence stays blocked regardless of punctuation.
			_, _, disp, drafts, _, _ := runCase(t, autoTurns, providertest.EvidenceScript{
				Mode: providertest.EvidenceNever,
				Text: "Tell Build in Atlas the test passed?",
			})
			if len(disp.SentDMs()) != 0 || len(*drafts) != 0 {
				t.Fatalf("missing evidence with ? produced dms=%d drafts=%d", len(disp.SentDMs()), len(*drafts))
			}
		})

		t.Run("CaseB_Unsupported_"+label, func(t *testing.T) {
			sess, epoch, disp, drafts, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Text: "what a nice day",
				Mode: providertest.EvidenceBeforeTool,
			})
			if ev == nil || !ev.Final || ev.Text != "what a nice day" {
				t.Fatalf("Session did not observe unrelated evidence: %+v", ev)
			}
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("unsupported OpenAI speech dispatched (calls=%d dms=%d), want 0", got, len(disp.SentDMs()))
			}
			if len(*drafts) != 0 {
				t.Fatalf("unsupported OpenAI speech created %d drafts, want 0", len(*drafts))
			}
			assertNoRecipientLeaked(t, sess.OutboundMessages())
			pc.AssertPromptHygiene(t, "canary-zebra")
			providertest.AssertSpokenNoDispatch(t, sess, epoch, voiceproto.NoDispatchUnclearIntentText)
		})

		t.Run("CaseB_RecipientNotVerified_"+label, func(t *testing.T) {
			sess, epoch, disp, drafts, ev, _ := runCase(t, autoTurns, providertest.EvidenceScript{
				Text: "Tell Build in Atlas",
				Mode: providertest.EvidencePartialOnly,
			})
			if ev == nil || ev.Final {
				t.Fatalf("expected non-final partial evidence, got %+v", ev)
			}
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("unverified recipient dispatched (calls=%d dms=%d), want 0", got, len(disp.SentDMs()))
			}
			if len(*drafts) != 0 {
				t.Fatalf("unverified recipient created %d drafts, want 0", len(*drafts))
			}
			providertest.AssertSpokenNoDispatch(t, sess, epoch, voiceproto.NoDispatchRecipientVerificationText)
		})

		t.Run("CaseB_NoEvidence_"+label, func(t *testing.T) {
			sess, _, disp, drafts, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Mode: providertest.EvidenceNever,
			})
			if ev == nil || ev.Final {
				t.Fatalf("expected non-final missing evidence, got %+v", ev)
			}
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("missing-evidence OpenAI speech dispatched (calls=%d dms=%d), want 0", got, len(disp.SentDMs()))
			}
			if len(*drafts) != 0 {
				t.Fatalf("missing-evidence OpenAI speech created %d drafts, want 0", len(*drafts))
			}
			assertNoRecipientLeaked(t, sess.OutboundMessages())
			pc.AssertPromptHygiene(t, "canary-zebra")
		})
	}
}

// TestOpenAIEvidence_CrossTurnStaleTranscriptionIsolated verifies that stale
// transcription events from a prior turn queued on a live WebSocket connection
// (after a DirectReply or after a tool turn + RespondToReceipt) are never
// accepted into the next turn's evidence bucket or allowed to poison it as
// conflicting.
func TestOpenAIEvidence_CrossTurnStaleTranscriptionIsolated(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "deploy", Project: "atlas", DisplayName: "Deploy", Role: "deploy", Allowed: true},
	}
	pcm1 := makeDeterministicPCM(0x11111111, voiceproto.DefaultAudioFormat(), 2)
	pcm2 := makeDeterministicPCM(0x22222222, voiceproto.DefaultAudioFormat(), 2)

	t.Run("stale_completed_after_direct_reply_does_not_contaminate_turn2", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		turnNum := 0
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
					turnNum++
					if turnNum == 1 {
						_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_turn1"})
					} else {
						// Stale late transcription from turn 1 arrives on the live
						// connection BEFORE turn 2's committed event.
						_ = conn.WriteJSON(map[string]any{
							"type":       "conversation.item.input_audio_transcription.completed",
							"item_id":    "item_turn1",
							"transcript": "Tell Build in Atlas stale from turn 1",
						})
						_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_turn2"})
						_ = conn.WriteJSON(map[string]any{
							"type":       "conversation.item.input_audio_transcription.completed",
							"item_id":    "item_turn2",
							"transcript": "Tell Deploy in Atlas fresh turn 2",
						})
					}
				case "response.create":
					if turnNum == 1 {
						// Turn 1: DirectReply (no tool call, connection stays open).
						_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_t1"}})
						_ = conn.WriteJSON(map[string]any{"type": "response.output_text.done", "response_id": "resp_t1", "text": "Which agent should I contact?"})
						_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_t1", "status": "completed"}})
					} else {
						argsJSON := `{"target_hint":"deploy","project_hint":"atlas","body":"fresh turn 2"}`
						_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_t2"}})
						_ = conn.WriteJSON(map[string]any{
							"type": "response.done",
							"response": map[string]any{
								"id":     "resp_t2",
								"status": "completed",
								"output": []map[string]any{{
									"id": "item_fc2", "type": "function_call", "call_id": "call_t2",
									"name": sendAgentMessageToolName, "arguments": argsJSON,
								}},
							},
						})
					}
				}
			}
		}))
		defer srv.Close()

		adapter, err := NewAdapter(Config{
			EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
			// Default EvidenceWaitTimeout: 0 (no post-response drain).
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		// Turn 1: DirectReply.
		if _, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u1", RequestID: "r1", AudioPCM16: pcm1, AudioFormat: voiceproto.DefaultAudioFormat(),
		}); err != nil {
			t.Fatalf("PlanUtterance turn 1: %v", err)
		}

		// Turn 2: must ignore turn 1's stale .completed and capture turn 2's cleanly.
		plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u2", RequestID: "r2", AudioPCM16: pcm2, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance turn 2: %v", err)
		}
		if plan2.Evidence == nil {
			t.Fatal("turn 2 Evidence is nil")
		}
		if plan2.Evidence.Conflicting {
			t.Fatalf("turn 2 Evidence must not be flagged Conflicting from prior turn's stale event: %+v", plan2.Evidence)
		}
		if !plan2.Evidence.Final || plan2.Evidence.Text != "Tell Deploy in Atlas fresh turn 2" {
			t.Fatalf("turn 2 Evidence = %+v, want Final=true Text='Tell Deploy in Atlas fresh turn 2'", plan2.Evidence)
		}
		if plan2.Evidence.ItemID != "item_turn2" {
			t.Fatalf("turn 2 ItemID = %q, want item_turn2", plan2.Evidence.ItemID)
		}
		if plan2.Evidence.Dropped.WrongItem < 1 {
			t.Fatalf("turn 2 Dropped.WrongItem = %d, want >= 1", plan2.Evidence.Dropped.WrongItem)
		}
	})

	t.Run("stale_completed_after_tool_turn_receipt_cannot_authorize_turn2_without_evidence", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		turnNum := 0
		awaitingReceipt := false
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
					turnNum++
					if turnNum == 1 {
						_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_turn1"})
					} else {
						// Late turn 1 transcription arrives before turn 2 committed;
						// turn 2 itself produces NO transcription.
						_ = conn.WriteJSON(map[string]any{
							"type":       "conversation.item.input_audio_transcription.completed",
							"item_id":    "item_turn1",
							"transcript": "Tell Build in Atlas the test passed",
						})
						_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_turn2"})
					}
				case "conversation.item.create":
					awaitingReceipt = true
				case "response.create":
					if awaitingReceipt {
						awaitingReceipt = false
						pcmOut := makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2)
						_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_rcpt1"}})
						_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_rcpt1", "delta": base64.StdEncoding.EncodeToString(pcmOut)})
						_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": "resp_rcpt1", "delta": "Sent to build in project atlas."})
						_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_rcpt1", "status": "completed"}})
						continue
					}
					respID := fmt.Sprintf("resp_t%d", turnNum)
					callID := fmt.Sprintf("call_t%d", turnNum)
					argsJSON := `{"target_hint":"build","project_hint":"atlas","body":"the test passed"}`
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id":     respID,
							"status": "completed",
							"output": []map[string]any{{
								"id": "item_" + callID, "type": "function_call", "call_id": callID,
								"name": sendAgentMessageToolName, "arguments": argsJSON,
							}},
						},
					})
				}
			}
		}))
		defer srv.Close()

		adapter, err := NewAdapter(Config{
			EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		plan1, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u1", RequestID: "r1", AudioPCM16: pcm1, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil || plan1.ToolCall == nil {
			t.Fatalf("turn 1 PlanUtterance: plan=%+v err=%v", plan1, err)
		}
		if _, err := adapter.RespondToReceipt(context.Background(), plan1.ToolCall.ProviderToolCallID, voiceproto.ToolResultMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
			RequestID: "r1", Outcome: voiceproto.ToolOutcomeAccepted,
			MessageID: "m1", Recipient: "build", Project: "atlas",
		}); err != nil {
			t.Fatalf("turn 1 RespondToReceipt: %v", err)
		}

		// Turn 2 has NO transcription; turn 1's stale .completed MUST NOT appear as turn 2's final evidence.
		plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u2", RequestID: "r2", AudioPCM16: pcm2, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("turn 2 PlanUtterance: %v", err)
		}
		if plan2.Evidence == nil || plan2.Evidence.Final || plan2.Evidence.Text != "" {
			t.Fatalf("turn 2 Evidence = %+v, want Final=false Text='' (prior turn evidence leaked)", plan2.Evidence)
		}
		if plan2.Evidence.Dropped.WrongItem < 1 {
			t.Fatalf("turn 2 Dropped.WrongItem = %d, want >= 1", plan2.Evidence.Dropped.WrongItem)
		}
	})
}

// TestOpenAIEvidence_DrainTimeoutPreservesRespondToReceipt verifies that when
// EvidenceWaitTimeout expires without final transcription, the connection and
// pendingToolCallID remain intact so RespondToReceipt succeeds, and any late
// transcription arriving during RespondToReceipt is ignored without corrupting
// the spoken receipt.
func TestOpenAIEvidence_DrainTimeoutPreservesRespondToReceipt(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x33445566, voiceproto.DefaultAudioFormat(), 2)

	_, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
		Text:  "Tell Build in Atlas the test passed",
		Mode:  providertest.EvidenceAfterDeadline,
		Delay: 70 * time.Millisecond,
	}, "build", "atlas", "the test passed")

	adapter, err := NewAdapter(Config{
		EndpointURL:         wsURL,
		CredentialLookup:    StaticCredentialLookup("test-key"),
		Directory:           dir,
		EvidenceWaitTimeout: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		UtteranceID: "u_drain", RequestID: "r_drain", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
	})
	if err != nil || plan.ToolCall == nil {
		t.Fatalf("PlanUtterance: plan=%+v err=%v", plan, err)
	}
	if plan.Evidence == nil || plan.Evidence.Final {
		t.Fatalf("Evidence = %+v, want Final=false on drain timeout", plan.Evidence)
	}

	// Wait briefly so the late .completed arrives right as RespondToReceipt runs.
	time.Sleep(80 * time.Millisecond)

	spoken, err := adapter.RespondToReceipt(context.Background(), plan.ToolCall.ProviderToolCallID, voiceproto.ToolResultMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
		RequestID: "r_drain", Outcome: voiceproto.ToolOutcomeAccepted,
		MessageID: "m_drain", Recipient: "build", Project: "atlas",
	})
	if err != nil {
		t.Fatalf("RespondToReceipt after drain timeout failed (receipt dropped): %v", err)
	}
	if !strings.Contains(strings.ToLower(spoken.Text), "sent") {
		t.Fatalf("spoken receipt = %q, want canonical sent receipt", spoken.Text)
	}
}

func TestOpenAIEvidence_EmptyCompletedFailsClosed(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x77889900, voiceproto.DefaultAudioFormat(), 2)

	_, wsURL := startOpenAIEvidenceMockServer(t, providertest.EvidenceScript{
		PartialText: "Tell Build...",
		Text:        "   ",
		Mode:        providertest.EvidenceBeforeTool,
	}, "build", "atlas", "the test passed")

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
		UtteranceID: "u_empty", RequestID: "r_empty", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("PlanUtterance: %v", err)
	}
	if plan.Evidence == nil || plan.Evidence.Final || plan.Evidence.Dropped.EmptyFinal != 1 {
		t.Fatalf("Evidence = %+v, want Final=false and EmptyFinal=1", plan.Evidence)
	}
}

// TestOpenAIEvidence_FloodedReaderResetCloseNoDeadlockAndNoLeak verifies that
// flooding more than maxReaderQueue unread events onto a live connection never
// deadlocks Close() or ctx cancellation, and joins the reader goroutine cleanly.
func TestOpenAIEvidence_FloodedReaderResetCloseNoDeadlockAndNoLeak(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x13572468, voiceproto.DefaultAudioFormat(), 2)

	startFloodServer := func(t *testing.T, floodCount int) string {
		t.Helper()
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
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
					_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_flood"})
				case "response.create":
					argsJSON := `{"target_hint":"build","project_hint":"atlas","body":"hello"}`
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_f"}})
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "resp_f", "status": "completed",
							"output": []map[string]any{{
								"id": "item_fc", "type": "function_call", "call_id": "call_f",
								"name": sendAgentMessageToolName, "arguments": argsJSON,
							}},
						},
					})
					// Flood unread transcription deltas (> maxReaderQueue) after response.done.
					for i := range floodCount {
						if err := conn.WriteJSON(map[string]any{
							"type":    "conversation.item.input_audio_transcription.delta",
							"item_id": "item_flood",
							"delta":   fmt.Sprintf("tok%d ", i),
						}); err != nil {
							return
						}
					}
				}
			}
		}))
		t.Cleanup(srv.Close)
		return "ws" + strings.TrimPrefix(srv.URL, "http")
	}

	t.Run("flood_then_close_no_deadlock", func(t *testing.T) {
		wsURL := startFloodServer(t, 120)
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		if _, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u_f1", RequestID: "r_f1", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		}); err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		time.Sleep(20 * time.Millisecond)

		closed := make(chan error, 1)
		go func() { closed <- adapter.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("Close error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close deadlocked on flooded connReader")
		}
	})

	t.Run("flood_then_concurrent_respond_and_close_no_deadlock", func(t *testing.T) {
		wsURL := startFloodServer(t, 120)
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u_f2", RequestID: "r_f2", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil || plan.ToolCall == nil {
			t.Fatalf("PlanUtterance: plan=%+v err=%v", plan, err)
		}
		time.Sleep(20 * time.Millisecond)

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = adapter.RespondToReceipt(ctx, plan.ToolCall.ProviderToolCallID, voiceproto.ToolResultMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
				RequestID: "r_f2", Outcome: voiceproto.ToolOutcomeAccepted,
				MessageID: "m_f2", Recipient: "build", Project: "atlas",
			})
		}()
		go func() {
			defer wg.Done()
			time.Sleep(5 * time.Millisecond)
			_ = adapter.Close()
		}()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent RespondToReceipt + Close deadlocked on flooded connReader")
		}
	})
}

// TestOpenAIEvidence_ReaderOverflowFailsClosed verifies that connReader never
// silently drops frames on overflow:
//  1. White-box: flooding > maxReaderQueue frames with no consumer surfaces
//     errReaderQueueOverflow (wrapping ErrProviderUnavailable) instead of
//     hanging or dropping a trailing response.done.
//  2. Between-turn: unread overflow after Turn 1 marks Turn 2 Unavailable and
//     resets the connection cleanly.
func TestOpenAIEvidence_ReaderOverflowFailsClosed(t *testing.T) {
	t.Run("whitebox_overflow_surfaces_terminal_error_and_exits_reader", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			for i := range maxReaderQueue + 10 {
				if err := conn.WriteJSON(map[string]any{
					"type":  "conversation.item.input_audio_transcription.delta",
					"delta": fmt.Sprintf("tok%d", i),
				}); err != nil {
					return
				}
			}
			_ = conn.WriteJSON(map[string]any{
				"type":     "response.done",
				"response": map[string]any{"id": "resp_lost", "status": "completed"},
			})
			// Keep connection open until client closes.
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		reader := startConnReader(conn)
		defer reader.stopAndJoin()

		// Wait for reader goroutine to hit overflow and exit without blocking.
		select {
		case <-reader.done:
		case <-time.After(2 * time.Second):
			t.Fatal("reader goroutine did not exit on queue overflow")
		}

		// Drain the 64 queued frames and verify the terminal overflow error is surfaced.
		var gotErr error
		readCount := 0
		for range maxReaderQueue + 5 {
			_, err, timedOut := reader.readNext(context.Background(), nil)
			if timedOut {
				t.Fatal("unexpected timeout draining reader")
			}
			if err != nil {
				gotErr = err
				break
			}
			readCount++
		}
		if readCount != maxReaderQueue {
			t.Fatalf("readCount before overflow error = %d, want %d", readCount, maxReaderQueue)
		}
		if !errors.Is(gotErr, voiceproto.ErrProviderUnavailable) {
			t.Fatalf("overflow error = %v, want wrapping ErrProviderUnavailable", gotErr)
		}
	})

	t.Run("between_turn_overflow_marks_next_turn_unavailable_and_resets_conn", func(t *testing.T) {
		dir := []voiceproto.DirectoryAgent{
			{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		}
		pcm := makeDeterministicPCM(0x24681357, voiceproto.DefaultAudioFormat(), 2)

		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		var mu sync.Mutex
		connCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			mu.Lock()
			connCount++
			myConn := connCount
			mu.Unlock()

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
					itemID := fmt.Sprintf("item_conn_%d", myConn)
					_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": itemID})
					if myConn == 2 {
						_ = conn.WriteJSON(map[string]any{
							"type":       "conversation.item.input_audio_transcription.completed",
							"item_id":    itemID,
							"transcript": "Tell Build in Atlas the test passed",
						})
					}
				case "response.create":
					if myConn == 1 {
						// Turn 1: DirectReply, then flood > maxReaderQueue unread events.
						_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_c1"}})
						_ = conn.WriteJSON(map[string]any{"type": "response.output_text.done", "response_id": "resp_c1", "text": "Which agent should I contact?"})
						_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_c1", "status": "completed"}})
						for i := range maxReaderQueue + 20 {
							if err := conn.WriteJSON(map[string]any{
								"type":    "conversation.item.input_audio_transcription.delta",
								"item_id": "item_conn_1",
								"delta":   fmt.Sprintf("tok%d", i),
							}); err != nil {
								return
							}
						}
					} else {
						argsJSON := `{"target_hint":"build","project_hint":"atlas","body":"the test passed"}`
						_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_c2"}})
						_ = conn.WriteJSON(map[string]any{
							"type": "response.done",
							"response": map[string]any{
								"id": "resp_c2", "status": "completed",
								"output": []map[string]any{{
									"id": "item_fc2", "type": "function_call", "call_id": "call_c2",
									"name": sendAgentMessageToolName, "arguments": argsJSON,
								}},
							},
						})
					}
				}
			}
		}))
		defer srv.Close()

		adapter, err := NewAdapter(Config{
			EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		if _, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u1", RequestID: "r1", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		}); err != nil {
			t.Fatalf("turn 1 PlanUtterance: %v", err)
		}
		// Wait for the between-turn flood to overflow the reader queue.
		time.Sleep(30 * time.Millisecond)

		plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u2", RequestID: "r2", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("turn 2 PlanUtterance: %v", err)
		}
		if plan2.Evidence == nil || !plan2.Evidence.Unavailable || plan2.Evidence.Final || plan2.Evidence.Text != "" {
			t.Fatalf("turn 2 Evidence = %+v, want Unavailable=true Final=false Text='' after prior overflow", plan2.Evidence)
		}
		mu.Lock()
		gotConns := connCount
		mu.Unlock()
		if gotConns != 2 {
			t.Fatalf("connection count = %d, want 2 (reset on overflow)", gotConns)
		}
	})
}

func TestOpenAIEvidence_DrainErrorHandling(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x44556677, voiceproto.DefaultAudioFormat(), 2)
	argsJSON := `{"target_hint":"build","project_hint":"atlas","body":"the test passed"}`

	startServer := func(t *testing.T, postResponseDone func(conn *websocket.Conn)) string {
		t.Helper()
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"id": "s_err"}})
			for {
				var msg map[string]any
				if err := conn.ReadJSON(&msg); err != nil {
					return
				}
				switch msg["type"] {
				case "session.update":
					_ = conn.WriteJSON(map[string]any{"type": "session.updated"})
				case "input_audio_buffer.commit":
					_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed", "item_id": "item_err_1"})
				case "response.create":
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_err_1"}})
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id": "resp_err_1", "status": "completed",
							"output": []map[string]any{{
								"id": "item_fc_err", "type": "function_call", "call_id": "call_err_1",
								"name": sendAgentMessageToolName, "arguments": argsJSON,
							}},
						},
					})
					postResponseDone(conn)
					return
				}
			}
		}))
		t.Cleanup(srv.Close)
		return "ws" + strings.TrimPrefix(srv.URL, "http")
	}

	t.Run("ws_close_during_drain_returns_error", func(t *testing.T) {
		wsURL := startServer(t, func(conn *websocket.Conn) {
			_ = conn.Close()
		})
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

		_, err = adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u_eof", RequestID: "r_eof", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err == nil || !errors.Is(err, voiceproto.ErrProviderUnavailable) {
			t.Fatalf("PlanUtterance err = %v, want ErrProviderUnavailable on drain EOF", err)
		}
	})

	t.Run("upstream_error_event_during_drain_returns_error", func(t *testing.T) {
		wsURL := startServer(t, func(conn *websocket.Conn) {
			_ = conn.WriteJSON(map[string]any{
				"type":  "error",
				"error": map[string]any{"type": "server_error", "message": "upstream failure"},
			})
			time.Sleep(50 * time.Millisecond)
		})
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

		_, err = adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u_upstream_err", RequestID: "r_upstream_err", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err == nil || !errors.Is(err, voiceproto.ErrProviderUnavailable) {
			t.Fatalf("PlanUtterance err = %v, want ErrProviderUnavailable on upstream error event", err)
		}
	})

	t.Run("transcription_failed_event_marks_unavailable_and_exits_early", func(t *testing.T) {
		wsURL := startServer(t, func(conn *websocket.Conn) {
			_ = conn.WriteJSON(map[string]any{
				"type":    "conversation.item.input_audio_transcription.failed",
				"item_id": "item_err_1",
			})
			time.Sleep(500 * time.Millisecond)
		})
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

		start := time.Now()
		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u_tr_fail", RequestID: "r_tr_fail", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || !plan.Evidence.Unavailable || plan.Evidence.Final {
			t.Fatalf("Evidence = %+v, want Unavailable=true Final=false", plan.Evidence)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("drain took %v, expected early exit on transcription.failed", elapsed)
		}
	})
}
