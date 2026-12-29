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
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

// evidenceMockServer is an offline Gemini Live mock that emits scripted
// serverContent.inputTranscription events per providertest.EvidenceScript and
// captures setup/user prompts for hygiene verification (design §2.2, §6.2).
// Kept available for future Gemini evidence design work; the Gemini adapter
// currently marks every turn Unavailable (fail closed) without requesting
// inputAudioTranscription.
type evidenceMockServer struct {
	mu                      sync.Mutex
	script                  providertest.EvidenceScript
	toolTarget              string
	toolProject             string
	toolBody                string
	sawInputAudioTranscribe bool
	connCount               int
	promptCapture           *providertest.PromptCapture
	// synthTag, when non-zero, answers every text clientContent turn with
	// audio carrying this marker; the output transcript is faithful unless
	// synthSilent is set (then no transcript is reported).
	synthTag    uint32
	synthSilent bool
	synthCount  int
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

		ms.mu.Lock()
		ms.connCount++
		ms.mu.Unlock()

		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			if setupRaw, ok := raw["setup"]; ok {
				var rawSetup map[string]json.RawMessage
				if err := json.Unmarshal(setupRaw, &rawSetup); err == nil {
					if _, hasInputTranscribe := rawSetup["inputAudioTranscription"]; hasInputTranscribe {
						ms.mu.Lock()
						ms.sawInputAudioTranscribe = true
						ms.mu.Unlock()
					}
				}
				var sp setupPayload
				if err := json.Unmarshal(setupRaw, &sp); err == nil && sp.SystemInstruction != nil {
					for _, p := range sp.SystemInstruction.Parts {
						if p.Text != "" {
							ms.promptCapture.RecordSystemInstruction(p.Text)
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
								// Isolated synthesis: speak (and report) the text asked for.
								if ms.synthTag == 0 {
									spoken := p.Text
									if payload, ok := extractOfferJSONPayload(spoken); ok {
										spoken = payload
									}
									_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0002, voiceproto.DefaultAudioFormat(), 2), spoken, true))
								}
							}
						}
					}
				}
				if ms.synthTag != 0 {
					text := clientContentText(map[string]any{"clientContent": decodeAny(ccRaw)})
					if payload, ok := extractOfferJSONPayload(text); ok {
						text = payload
					}
					transcript := text
					if ms.synthSilent {
						transcript = ""
					}
					ms.mu.Lock()
					ms.synthCount++
					ms.mu.Unlock()
					_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(ms.synthTag, voiceproto.DefaultAudioFormat(), 3), transcript, true))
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

			default:
				if sc.Delay > 0 {
					time.Sleep(sc.Delay)
				}
				emitToolCall()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return ms, "ws" + strings.TrimPrefix(srv.URL, "http")
}

// TestGeminiEvidence_AlwaysUnavailableAndSetupUnchanged verifies that Gemini
// does not enable inputAudioTranscription in setup, preserves connection reuse
// across settled turns, and reports Unavailable (fail closed) on every turn
// pending a design decision for itemless attribution.
func TestGeminiEvidence_AlwaysUnavailableAndSetupUnchanged(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}
	pcm := makeDeterministicPCM(0x11223344, voiceproto.DefaultAudioFormat(), 4)

	modes := []struct {
		name   string
		script providertest.EvidenceScript
	}{
		{
			name: "before_tool_still_unavailable",
			script: providertest.EvidenceScript{
				Text: "Tell Build in Atlas the test passed",
				Mode: providertest.EvidenceBeforeTool,
			},
		},
		{
			name: "partial_only_unavailable",
			script: providertest.EvidenceScript{
				PartialText: "Tell Build...",
				Mode:        providertest.EvidencePartialOnly,
			},
		},
		{
			name: "never_unavailable",
			script: providertest.EvidenceScript{
				Mode: providertest.EvidenceNever,
			},
		},
		{
			name: "conflicting_unavailable",
			script: providertest.EvidenceScript{
				Text:         "Tell Build in Atlas the test passed",
				ConflictText: "Tell Deploy in Atlas the test failed",
				Mode:         providertest.EvidenceConflicting,
			},
		},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			ms, wsURL := startEvidenceMockServer(t, tc.script, "build", "atlas", "the test passed")
			adapter, err := NewAdapter(Config{
				EndpointURL:      wsURL,
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        dir,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			plan1, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
				UtteranceID: "u1", RequestID: "r1", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
			})
			if err != nil {
				t.Fatalf("PlanUtterance turn 1: %v", err)
			}
			ms.mu.Lock()
			sawInput := ms.sawInputAudioTranscribe
			ms.mu.Unlock()
			if sawInput {
				t.Fatal("Gemini setup must not enable inputAudioTranscription while Gemini evidence is disabled")
			}
			if plan1.Evidence == nil || !plan1.Evidence.Unavailable || plan1.Evidence.Final || plan1.Evidence.Text != "" {
				t.Fatalf("turn 1 Evidence = %+v, want Unavailable=true Final=false Text=''", plan1.Evidence)
			}
			if _, err := adapter.RespondToReceipt(context.Background(), plan1.ToolCall.ProviderToolCallID, voiceproto.ToolResultMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
				RequestID: "r1", Outcome: voiceproto.ToolOutcomeAccepted,
				MessageID: "m1", Recipient: "build", Project: "atlas",
			}); err != nil {
				t.Fatalf("RespondToReceipt turn 1: %v", err)
			}

			// Turn 2 reuses the same connection (connCount == 1) and also reports Unavailable.
			plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
				UtteranceID: "u2", RequestID: "r2", AudioPCM16: pcm, AudioFormat: voiceproto.DefaultAudioFormat(),
			})
			if err != nil {
				t.Fatalf("PlanUtterance turn 2: %v", err)
			}
			if plan2.Evidence == nil || !plan2.Evidence.Unavailable || plan2.Evidence.Final || plan2.Evidence.Text != "" {
				t.Fatalf("turn 2 Evidence = %+v, want Unavailable=true Final=false Text=''", plan2.Evidence)
			}
			ms.mu.Lock()
			conns := ms.connCount
			ms.mu.Unlock()
			if conns != 1 {
				t.Fatalf("connection count = %d, want 1 (reused connection)", conns)
			}
			ms.promptCapture.AssertPromptHygiene(t, "canary-zebra")
		})
	}
}

func TestGeminiPairedAB_BuildInAtlas_GuardedContract(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}

	runCase := func(t *testing.T, autoTurns bool, script providertest.EvidenceScript) (*voiceproto.Session, uint64, *voiceproto.SimDispatcher, *voiceproto.SealedEvidence, *providertest.PromptCapture) {
		t.Helper()
		ms, wsURL := startEvidenceMockServer(t, script, "build", "atlas", "the test passed")
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		disp := voiceproto.NewSimDispatcher(dir)
		var observed *voiceproto.SealedEvidence
		sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
			SessionID:            "vs_gemini_ab",
			EnforcePreSendGround: true,
			Directory:            dir,
			EvidenceObserver: func(_ voiceproto.EvidenceTurnKey, sealed *voiceproto.SealedEvidence) {
				cp := *sealed
				observed = &cp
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
		return sess, ready.Epoch, disp, observed, ms.promptCapture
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
		// Binding design amendment 1: Gemini evidence is Unavailable on every
		// turn (no item_id). Under G3a enforcement, speech fails closed with 0
		// dispatches; explicit ui_gesture / draft_confirmed dispatches once.
		t.Run("CaseA_UnavailableFailsClosedThenUIGestureSends_"+label, func(t *testing.T) {
			sess, epoch, disp, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Text: "Tell Build in Atlas the test passed",
				Mode: providertest.EvidenceBeforeTool,
			})
			if ev == nil || !ev.Unavailable || ev.Final || ev.Text != "" {
				t.Fatalf("Session Gemini evidence = %+v, want Unavailable=true Final=false Text=''", ev)
			}
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("Gemini Unavailable speech dispatched (calls=%d dms=%d), want 0", got, len(disp.SentDMs()))
			}
			assertNoRecipientLeaked(t, sess.OutboundMessages())
			pc.AssertPromptHygiene(t, "canary-zebra")

			// Supported send via ui_gesture origin with pinned destination.
			res, err := disp.ResolveTarget(context.Background(), voiceproto.ResolveTargetRequest{
				TargetHint:  "build",
				ProjectHint: "atlas",
			})
			if err != nil || res.Target == nil {
				t.Fatalf("ResolveTarget: res=%+v err=%v", res, err)
			}
			out, err := sess.GuardedSend(context.Background(), voiceproto.SendInput{
				Origin:            ground.OriginUIGesture,
				TurnEpoch:         epoch,
				RequestID:         "req_gemini_ui",
				ActionID:          "act_gemini_ui",
				Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				PinnedAgentID:     res.Target.AgentID,
				PinnedFingerprint: res.Target.Fingerprint,
			})
			if err != nil || out.Kind != voiceproto.SendOutcomeDispatched || len(disp.SentDMs()) != 1 {
				t.Fatalf("ui_gesture send failed: out=%+v err=%v dms=%d", out, err, len(disp.SentDMs()))
			}
		})

		// Gemini carries no transcript evidence, so punctuation can neither
		// recognize nor authorize a send: every paired request and question
		// stays at zero dispatches.
		t.Run("Punctuation_Pairs_NoDispatch_"+label, func(t *testing.T) {
			for _, text := range []string{
				"Could you tell Build in Atlas the test passed",
				"Could you tell Build in Atlas the test passed?",
				"Tell Build in Atlas the test passed",
				"Tell Build in Atlas the test passed?",
				"Did you tell Build in Atlas the test passed?",
				"What did Build in Atlas say?",
				"Any pending replies?",
			} {
				sess, _, disp, ev, _ := runCase(t, autoTurns, providertest.EvidenceScript{
					Text: text,
					Mode: providertest.EvidenceBeforeTool,
				})
				if ev == nil || !ev.Unavailable || ev.Final || ev.Text != "" {
					t.Fatalf("%q: evidence = %+v, want Unavailable with no text", text, ev)
				}
				if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
					t.Fatalf("%q dispatched (calls=%d dms=%d), want 0", text, got, len(disp.SentDMs()))
				}
				assertNoRecipientLeaked(t, sess.OutboundMessages())
			}
		})

		t.Run("CaseB_Unsupported_"+label, func(t *testing.T) {
			sess, epoch, disp, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Text: "what a nice day",
				Mode: providertest.EvidenceBeforeTool,
			})
			if ev == nil || !ev.Unavailable || ev.Final {
				t.Fatalf("Session Gemini evidence = %+v, want Unavailable=true Final=false", ev)
			}
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("unsupported Gemini speech dispatched (calls=%d dms=%d), want 0", got, len(disp.SentDMs()))
			}
			assertNoRecipientLeaked(t, sess.OutboundMessages())
			pc.AssertPromptHygiene(t, "canary-zebra")
			// Gemini input transcription is unavailable evidence, so the turn is
			// a temporary failure with a retry line (no offer it could not answer), spoken once.
			providertest.AssertSpokenNoDispatch(t, sess, epoch, voiceproto.NoDispatchRetryText)
		})

		t.Run("CaseB_NoEvidence_"+label, func(t *testing.T) {
			sess, _, disp, ev, pc := runCase(t, autoTurns, providertest.EvidenceScript{
				Mode: providertest.EvidenceNever,
			})
			if ev == nil || !ev.Unavailable || ev.Final {
				t.Fatalf("expected Unavailable missing evidence, got %+v", ev)
			}
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("missing-evidence Gemini speech dispatched (calls=%d dms=%d), want 0", got, len(disp.SentDMs()))
			}
			assertNoRecipientLeaked(t, sess.OutboundMessages())
			pc.AssertPromptHygiene(t, "canary-zebra")
		})
	}
}

func decodeAny(raw json.RawMessage) any {
	var v any
	_ = json.Unmarshal(raw, &v)
	return v
}
