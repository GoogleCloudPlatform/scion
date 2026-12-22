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
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

// evidenceMockServer is an offline Gemini Live mock that emits scripted
// serverContent.inputTranscription events per providertest.EvidenceScript and
// captures setup/user prompts for hygiene verification (design §2.2, §6.2).
type evidenceMockServer struct {
	mu                      sync.Mutex
	script                  providertest.EvidenceScript
	toolTarget              string
	toolProject             string
	toolBody                string
	sawInputAudioTranscribe bool
	promptCapture           *providertest.PromptCapture
}

func startEvidenceMockServer(t *testing.T, script providertest.EvidenceScript, target, project, body string) (*evidenceMockServer, string) {
	t.Helper()
	ms := &evidenceMockServer{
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

		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			if setupRaw, ok := raw["setup"]; ok {
				var sp setupPayload
				if err := json.Unmarshal(setupRaw, &sp); err == nil {
					ms.mu.Lock()
					ms.sawInputAudioTranscribe = sp.InputAudioTranscription != nil
					ms.mu.Unlock()
					if sp.SystemInstruction != nil {
						for _, p := range sp.SystemInstruction.Parts {
							if p.Text != "" {
								ms.promptCapture.RecordSystemInstruction(p.Text)
							}
						}
					}
				}
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}
			if ccRaw, ok := raw["clientContent"]; ok {
				var cc clientContentPayload
				if err := json.Unmarshal(ccRaw, &cc); err == nil {
					for _, turn := range cc.Turns {
						for _, p := range turn.Parts {
							if p.Text != "" {
								ms.promptCapture.RecordUserPart(p.Text)
							}
						}
					}
				}
				continue
			}
			if _, ok := raw["toolResponse"]; ok {
				_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2), "Sent to "+target+" in project "+project+".", true))
				continue
			}
			rtRaw, ok := raw["realtimeInput"]
			if !ok {
				continue
			}
			var rt realtimeInputPayload
			if err := json.Unmarshal(rtRaw, &rt); err != nil {
				return
			}
			if rt.ActivityEnd == nil {
				continue
			}

			ms.mu.Lock()
			sc := ms.script
			ms.mu.Unlock()

			emitToolCall := func() {
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{{
							"id":   "fc_ev_1",
							"name": sendAgentMessageToolName,
							"args": map[string]any{
								"target_hint":  ms.toolTarget,
								"project_hint": ms.toolProject,
								"body":         ms.toolBody,
							},
						}},
					},
				})
			}

			switch sc.Mode {
			case providertest.EvidenceBeforeTool:
				if sc.PartialText != "" {
					_ = conn.WriteJSON(map[string]any{
						"serverContent": map[string]any{
							"inputTranscription": map[string]any{"text": sc.PartialText, "finished": false},
						},
					})
				}
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]any{"text": sc.Text, "finished": true},
					},
				})
				emitToolCall()

			case providertest.EvidenceAfterToolInDeadline:
				emitToolCall()
				if sc.Delay > 0 {
					time.Sleep(sc.Delay)
				}
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]any{"text": sc.Text, "finished": true},
					},
				})

			case providertest.EvidenceAfterDeadline:
				emitToolCall()
				delay := sc.Delay
				if delay <= 0 {
					delay = 120 * time.Millisecond
				}
				time.Sleep(delay)
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]any{"text": sc.Text, "finished": true},
					},
				})

			case providertest.EvidenceNever:
				emitToolCall()

			case providertest.EvidencePartialOnly:
				partial := sc.PartialText
				if partial == "" {
					partial = sc.Text
				}
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]any{"text": partial, "finished": false},
					},
				})
				emitToolCall()

			case providertest.EvidenceAfterCancel:
				emitToolCall()
				// Block until the client cancels the turn and closes the socket.
				time.Sleep(250 * time.Millisecond)
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]any{"text": sc.Text, "finished": true},
					},
				})

			case providertest.EvidenceConflicting:
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]any{"text": sc.Text, "finished": true},
					},
				})
				conflict := sc.ConflictText
				if conflict == "" {
					conflict = "Tell Deploy in Atlas the test failed"
				}
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]any{"text": conflict, "finished": true},
					},
				})
				emitToolCall()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return ms, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func TestGeminiEvidencePrototype_CollectionModesAndSealing(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x11223344, voiceproto.DefaultAudioFormat(), 4)

	t.Run("before_tool", func(t *testing.T) {
		ms, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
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
		sawSetup := ms.sawInputAudioTranscribe
		ms.mu.Unlock()
		if !sawSetup {
			t.Fatal("setup payload did not request inputAudioTranscription")
		}
		if plan.Evidence == nil || !plan.Evidence.Final || plan.Evidence.Text != "Tell Build in Atlas the test passed" {
			t.Fatalf("Evidence = %+v, want final grounded transcript", plan.Evidence)
		}
		if plan.Evidence.ProposalToFinalWait != 0 {
			t.Fatalf("ProposalToFinalWait = %v, want 0 when evidence precedes toolCall", plan.Evidence.ProposalToFinalWait)
		}
		ms.promptCapture.AssertPromptHygiene(t, "canary-zebra")
	})

	t.Run("after_tool_in_deadline", func(t *testing.T) {
		_, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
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

	t.Run("after_deadline_seals_without_final", func(t *testing.T) {
		_, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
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
			UtteranceID: "u3", RequestID: "r3", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || plan.Evidence.Final {
			t.Fatalf("Evidence = %+v, want Final=false when transcript arrives after deadline", plan.Evidence)
		}
	})

	t.Run("partial_only_never_promoted_to_final", func(t *testing.T) {
		_, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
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
			UtteranceID: "u4", RequestID: "r4", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || plan.Evidence.Final {
			t.Fatalf("Evidence = %+v, partial-only MUST NOT promote to Final", plan.Evidence)
		}
	})

	t.Run("after_cancel_returns_context_canceled", func(t *testing.T) {
		_, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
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
			UtteranceID: "u5", RequestID: "r5", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err == nil {
			t.Fatal("expected context error when canceled during evidence drain")
		}
	})

	t.Run("conflicting_finals_flagged", func(t *testing.T) {
		_, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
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
			UtteranceID: "u6", RequestID: "r6", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || !plan.Evidence.Conflicting || plan.Evidence.Final {
			t.Fatalf("Evidence = %+v, want Conflicting=true Final=false", plan.Evidence)
		}
	})
}

func TestGeminiPairedAB_BuildInAtlas_GuardedContract(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}

	runCase := func(t *testing.T, autoTurns bool, script providertest.EvidenceScript) (*voiceproto.SimDispatcher, *voiceproto.SealedEvidence, *providertest.PromptCapture) {
		t.Helper()
		ms, wsURL := startEvidenceMockServer(t, script, "build", "atlas", "the test passed")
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
			SessionID: "vs_gemini_ab",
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

// TestGeminiEvidence_CrossTurnIsolationPreservesConnectionReuse verifies that
// Gemini reuses the WebSocket connection across settled turns (dial count == 1)
// while draining stale queued inputTranscription envelopes before the next turn,
// and resets before the next turn only when a prior turn had an unsettled
// evidence drain timeout.
func TestGeminiEvidence_CrossTurnIsolationPreservesConnectionReuse(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "deploy", Project: "atlas", DisplayName: "Deploy", Role: "deploy", Allowed: true},
	}
	pcm1 := makeDeterministicPCM(0x11111111, voiceproto.DefaultAudioFormat(), 2)
	pcm2 := makeDeterministicPCM(0x22222222, voiceproto.DefaultAudioFormat(), 2)

	t.Run("reuses_connection_after_direct_reply_and_drains_stale_input_transcription", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		var mu sync.Mutex
		connCount := 0
		turnCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()

			mu.Lock()
			connCount++
			mu.Unlock()

			for {
				var raw map[string]json.RawMessage
				if err := conn.ReadJSON(&raw); err != nil {
					return
				}
				if _, ok := raw["setup"]; ok {
					_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
					continue
				}
				rtRaw, ok := raw["realtimeInput"]
				if !ok {
					continue
				}
				var rt realtimeInputPayload
				if err := json.Unmarshal(rtRaw, &rt); err != nil || rt.ActivityEnd == nil {
					continue
				}
				mu.Lock()
				turnCount++
				turn := turnCount
				mu.Unlock()

				if turn == 1 {
					// Turn 1: DirectReply, immediately followed by a late stale
					// inputTranscription queued on the same connection.
					_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2), "Which agent should I contact?", true))
					_ = conn.WriteJSON(map[string]any{
						"serverContent": map[string]any{
							"inputTranscription": map[string]any{
								"text":     "Tell Build in Atlas stale from turn 1",
								"finished": true,
							},
						},
					})
				} else {
					// Turn 2 on the reused connection: emits toolCall with NO inputTranscription.
					_ = conn.WriteJSON(map[string]any{
						"toolCall": map[string]any{
							"functionCalls": []map[string]any{{
								"id":   "fc_t2",
								"name": sendAgentMessageToolName,
								"args": map[string]any{"target_hint": "build", "project_hint": "atlas", "body": "the test passed"},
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

		if _, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u1", RequestID: "r1", AudioPCM16: pcm1, AudioFormat: voiceproto.DefaultAudioFormat(),
		}); err != nil {
			t.Fatalf("turn 1 PlanUtterance: %v", err)
		}
		// Give connReader a moment to buffer the stale post-turn envelope.
		time.Sleep(15 * time.Millisecond)

		plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u2", RequestID: "r2", AudioPCM16: pcm2, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("turn 2 PlanUtterance: %v", err)
		}
		if plan2.Evidence == nil || plan2.Evidence.Final || plan2.Evidence.Text != "" {
			t.Fatalf("turn 2 Evidence = %+v, want Final=false Text='' (stale turn 1 transcript leaked)", plan2.Evidence)
		}
		mu.Lock()
		gotConns := connCount
		mu.Unlock()
		if gotConns != 1 {
			t.Fatalf("connection count = %d, want 1 (reused connection when evidence wait is disabled)", gotConns)
		}
	})

	t.Run("reuses_connection_after_tool_receipt_and_drains_stale_input_transcription", func(t *testing.T) {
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
			mu.Unlock()

			for {
				var raw map[string]json.RawMessage
				if err := conn.ReadJSON(&raw); err != nil {
					return
				}
				if _, ok := raw["setup"]; ok {
					_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
					continue
				}
				if _, ok := raw["toolResponse"]; ok {
					_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2), "Sent to build in project atlas.", true))
					// Queue a late stale inputTranscription after receipt completion.
					_ = conn.WriteJSON(map[string]any{
						"serverContent": map[string]any{
							"inputTranscription": map[string]any{
								"text":     "Tell Build in Atlas stale after receipt",
								"finished": true,
							},
						},
					})
					continue
				}
				rtRaw, ok := raw["realtimeInput"]
				if !ok {
					continue
				}
				var rt realtimeInputPayload
				if err := json.Unmarshal(rtRaw, &rt); err != nil || rt.ActivityEnd == nil {
					continue
				}
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{{
							"id":   "fc_turn",
							"name": sendAgentMessageToolName,
							"args": map[string]any{"target_hint": "build", "project_hint": "atlas", "body": "the test passed"},
						}},
					},
				})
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
		time.Sleep(15 * time.Millisecond)

		plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u2", RequestID: "r2", AudioPCM16: pcm2, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("turn 2 PlanUtterance: %v", err)
		}
		if plan2.Evidence == nil || plan2.Evidence.Final || plan2.Evidence.Text != "" {
			t.Fatalf("turn 2 Evidence = %+v, want Final=false Text='' (stale post-receipt transcript leaked)", plan2.Evidence)
		}
		mu.Lock()
		gotConns := connCount
		mu.Unlock()
		if gotConns != 1 {
			t.Fatalf("connection count = %d, want 1 (reused connection when evidence wait is disabled)", gotConns)
		}
	})

	t.Run("delayed_late_input_transcription_arriving_after_turn2_starts_marks_turn2_unavailable", func(t *testing.T) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		var mu sync.Mutex
		connCount := 0
		turnCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()

			mu.Lock()
			connCount++
			mu.Unlock()

			var writeMu sync.Mutex
			writeJSON := func(v any) {
				writeMu.Lock()
				defer writeMu.Unlock()
				_ = conn.WriteJSON(v)
			}

			for {
				var raw map[string]json.RawMessage
				if err := conn.ReadJSON(&raw); err != nil {
					return
				}
				if _, ok := raw["setup"]; ok {
					writeJSON(map[string]any{"setupComplete": map[string]any{}})
					continue
				}
				rtRaw, ok := raw["realtimeInput"]
				if !ok {
					continue
				}
				var rt realtimeInputPayload
				if err := json.Unmarshal(rtRaw, &rt); err != nil || rt.ActivityEnd == nil {
					continue
				}
				mu.Lock()
				turnCount++
				turn := turnCount
				mu.Unlock()

				if turn == 1 {
					// Turn 1: DirectReply with NO inputTranscription yet; emit
					// Turn 1's delayed inputTranscription AFTER Turn 2 starts.
					writeJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2), "Which agent should I contact?", true))
					go func() {
						time.Sleep(25 * time.Millisecond)
						writeJSON(map[string]any{
							"serverContent": map[string]any{
								"inputTranscription": map[string]any{
									"text":     "Tell Build in Atlas delayed from turn 1",
									"finished": true,
								},
							},
						})
					}()
				} else {
					// Turn 2: wait long enough for Turn 1's delayed transcript to arrive
					// inside Turn 2's window before emitting toolCall.
					time.Sleep(45 * time.Millisecond)
					writeJSON(map[string]any{
						"toolCall": map[string]any{
							"functionCalls": []map[string]any{{
								"id":   "fc_t2_delayed",
								"name": sendAgentMessageToolName,
								"args": map[string]any{"target_hint": "build", "project_hint": "atlas", "body": "the test passed"},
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

		if _, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u1", RequestID: "r1", AudioPCM16: pcm1, AudioFormat: voiceproto.DefaultAudioFormat(),
		}); err != nil {
			t.Fatalf("turn 1 PlanUtterance: %v", err)
		}

		// Turn 2 starts immediately before Turn 1's delayed transcription arrives.
		plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u2", RequestID: "r2", AudioPCM16: pcm2, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("turn 2 PlanUtterance: %v", err)
		}
		if plan2.Evidence == nil || !plan2.Evidence.Unavailable || plan2.Evidence.Final || plan2.Evidence.Text != "" {
			t.Fatalf("turn 2 Evidence = %+v, want Unavailable=true Final=false Text='' (fail closed, never attribute delayed turn 1 text)", plan2.Evidence)
		}
		mu.Lock()
		gotConns := connCount
		mu.Unlock()
		if gotConns != 1 {
			t.Fatalf("connection count = %d, want 1 (reused connection, fail-closed Unavailable without reconnect)", gotConns)
		}
	})
}

// TestGeminiEvidence_DrainTimeoutPreservesRespondToReceipt verifies that when
// EvidenceWaitTimeout expires without final inputTranscription, RespondToReceipt
// still succeeds on the same live connection (ignoring any late transcription
// arriving during receipt reads), and only the next PlanUtterance resets the
// unsettled connection.
func TestGeminiEvidence_DrainTimeoutPreservesRespondToReceipt(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x33445566, voiceproto.DefaultAudioFormat(), 2)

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

		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			if _, ok := raw["setup"]; ok {
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}
			if _, ok := raw["toolResponse"]; ok {
				// Emit late inputTranscription during RespondToReceipt reads,
				// followed by the real spoken receipt.
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"inputTranscription": map[string]any{"text": "Tell Build in Atlas the test passed", "finished": true},
					},
				})
				_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2), "Sent to build in project atlas.", true))
				continue
			}
			rtRaw, ok := raw["realtimeInput"]
			if !ok {
				continue
			}
			var rt realtimeInputPayload
			if err := json.Unmarshal(rtRaw, &rt); err != nil || rt.ActivityEnd == nil {
				continue
			}
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{{
						"id":   "fc_drain",
						"name": sendAgentMessageToolName,
						"args": map[string]any{"target_hint": "build", "project_hint": "atlas", "body": "the test passed"},
					}},
				},
			})
			_ = myConn
		}
	}))
	defer srv.Close()

	adapter, err := NewAdapter(Config{
		EndpointURL:         "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup:    StaticCredentialLookup("test-key"),
		Directory:           dir,
		EvidenceWaitTimeout: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	plan1, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		UtteranceID: "u_drain1", RequestID: "r_drain1", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
	})
	if err != nil || plan1.ToolCall == nil {
		t.Fatalf("PlanUtterance turn 1: plan=%+v err=%v", plan1, err)
	}
	if plan1.Evidence == nil || plan1.Evidence.Final {
		t.Fatalf("Evidence = %+v, want Final=false on drain timeout", plan1.Evidence)
	}

	spoken, err := adapter.RespondToReceipt(context.Background(), plan1.ToolCall.ProviderToolCallID, voiceproto.ToolResultMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
		RequestID: "r_drain1", Outcome: voiceproto.ToolOutcomeAccepted,
		MessageID: "m_drain1", Recipient: "build", Project: "atlas",
	})
	if err != nil {
		t.Fatalf("RespondToReceipt after drain timeout failed: %v", err)
	}
	if !strings.Contains(strings.ToLower(spoken.Text), "sent") {
		t.Fatalf("spoken receipt = %q, want canonical sent receipt", spoken.Text)
	}
	mu.Lock()
	connsAfterReceipt := connCount
	mu.Unlock()
	if connsAfterReceipt != 1 {
		t.Fatalf("connections after RespondToReceipt = %d, want 1 (same live session)", connsAfterReceipt)
	}

	// Next PlanUtterance reuses the connection (no unconditional reconnect)
	// and marks its evidence Unavailable (fail closed) because Turn 1 timed out
	// without a final transcription.
	plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		UtteranceID: "u_drain2", RequestID: "r_drain2", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("PlanUtterance turn 2: %v", err)
	}
	if plan2.Evidence == nil || !plan2.Evidence.Unavailable || plan2.Evidence.Final || plan2.Evidence.Text != "" {
		t.Fatalf("turn 2 Evidence = %+v, want Unavailable=true Final=false Text=''", plan2.Evidence)
	}
	mu.Lock()
	connsAfterTurn2 := connCount
	mu.Unlock()
	if connsAfterTurn2 != 1 {
		t.Fatalf("connections after turn 2 = %d, want 1 (reused connection with fail-closed Unavailable)", connsAfterTurn2)
	}
}

func TestGeminiEvidence_EmptyAndIncrementalFragmentFinals(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x55667788, voiceproto.DefaultAudioFormat(), 2)

	t.Run("empty_finished_fails_closed", func(t *testing.T) {
		_, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
			Text: "   ",
			Mode: providertest.EvidenceBeforeTool,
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
			t.Fatalf("Evidence = %+v, want Final=false EmptyFinal=1", plan.Evidence)
		}
	})

	t.Run("incremental_partial_plus_final_fragment_accumulates", func(t *testing.T) {
		_, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
			PartialText: "Tell Build in Atlas ",
			Text:        "the test passed",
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
			UtteranceID: "u_frag", RequestID: "r_frag", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if plan.Evidence == nil || !plan.Evidence.Final || plan.Evidence.Text != "Tell Build in Atlas the test passed" {
			t.Fatalf("Evidence = %+v, want Final=true full accumulated text", plan.Evidence)
		}
	})
}

// TestGeminiEvidence_FloodedReaderResetCloseNoDeadlockAndNoLeak verifies that
// flooding more than maxReaderQueue unread envelopes onto a live connection
// never deadlocks Close() or concurrent RespondToReceipt + Close, and joins
// the reader goroutine cleanly.
func TestGeminiEvidence_FloodedReaderResetCloseNoDeadlockAndNoLeak(t *testing.T) {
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
			for {
				var raw map[string]json.RawMessage
				if err := conn.ReadJSON(&raw); err != nil {
					return
				}
				if _, ok := raw["setup"]; ok {
					_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
					continue
				}
				rtRaw, ok := raw["realtimeInput"]
				if !ok {
					continue
				}
				var rt realtimeInputPayload
				if err := json.Unmarshal(rtRaw, &rt); err != nil || rt.ActivityEnd == nil {
					continue
				}
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{{
							"id":   "fc_flood",
							"name": sendAgentMessageToolName,
							"args": map[string]any{"target_hint": "build", "project_hint": "atlas", "body": "hello"},
						}},
					},
				})
				for range floodCount {
					if err := conn.WriteJSON(map[string]any{
						"serverContent": map[string]any{
							"inputTranscription": map[string]any{"text": "chunk ", "finished": false},
						},
					}); err != nil {
						return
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
