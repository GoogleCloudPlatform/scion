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

//go:build !no_sqlite

package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

type hubTestDraftSink struct {
	mu        sync.Mutex
	proposals []voiceproto.DraftProposal
	consumed  map[string]bool
	created   chan voiceproto.DraftProposal
}

func newHubTestDraftSink() *hubTestDraftSink {
	return &hubTestDraftSink{
		consumed: make(map[string]bool),
		created:  make(chan voiceproto.DraftProposal, 8),
	}
}

func (s *hubTestDraftSink) CreateDraft(_ context.Context, proposal voiceproto.DraftProposal) (string, error) {
	s.mu.Lock()
	s.proposals = append(s.proposals, proposal)
	id := fmt.Sprintf("draft_%04d", len(s.proposals))
	s.mu.Unlock()
	select {
	case s.created <- proposal:
	default:
	}
	return id, nil
}

func (s *hubTestDraftSink) ConsumeDraft(_ context.Context, sessionID, requestID string, ref voiceproto.DraftRef, pinnedAgentID, pinnedFingerprint, body string) (voiceproto.ConsumedDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.consumed[ref.DraftID] {
		return voiceproto.ConsumedDraft{}, fmt.Errorf("draft %q already consumed", ref.DraftID)
	}
	for i, p := range s.proposals {
		if fmt.Sprintf("draft_%04d", i+1) == ref.DraftID &&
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

func (s *hubTestDraftSink) SettleDraft(_ context.Context, _ string, _ voiceproto.DraftRef, _ voiceproto.DraftOutcome, _ *voiceproto.DispatchReceipt, _ string) {
}

// TestDefaultConfig_EnforcePreSendGroundStagedOff pins the O2 staging default
// so production Hub wiring does not silently flip pre-send enforcement on
// before G3b (draft wire/store) and G6 (web draft card + blank composer) land.
func TestDefaultConfig_EnforcePreSendGroundStagedOff(t *testing.T) {
	assert.False(t, DefaultConfig().EnforcePreSendGround, "O2 staging: EnforcePreSendGround must default to false in G3a")
}

func (s *hubTestDraftSink) Proposals() []voiceproto.DraftProposal {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]voiceproto.DraftProposal, len(s.proposals))
	copy(out, s.proposals)
	return out
}

// drainWSForBlockedTurn reads any control frames emitted by a blocked/quiet
// turn for up to wait duration so tests can assert zero tool.result frames and
// zero leaked recipient names without waiting on a playback.end that will never
// arrive.
func drainWSForBlockedTurn(t *testing.T, conn *websocket.Conn, wait time.Duration) []voiceproto.Message {
	t.Helper()
	var msgs []voiceproto.Message
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, payload, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if mt != websocket.TextMessage {
			continue
		}
		m, decErr := voiceproto.UnmarshalMessage(payload)
		if decErr != nil {
			t.Fatalf("UnmarshalMessage: %v", decErr)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func lookupTestSession(t *testing.T, h *Handler, sessionID string) *voiceproto.Session {
	t.Helper()
	reg := h.Registry()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	rec, ok := reg.bySessionID[sessionID]
	require.True(t, ok, "active session %q must be registered", sessionID)
	return rec.Session
}

func assertNoNameInWSMessages(t *testing.T, msgs []voiceproto.Message, forbidden ...string) {
	t.Helper()
	for _, m := range msgs {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			t.Fatalf("unexpected tool.result emitted on blocked turn: %+v", tr)
		}
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		lower := strings.ToLower(string(raw))
		for _, name := range forbidden {
			assert.NotContains(t, lower, strings.ToLower(name), "outbound WS frame leaked forbidden name %q: %s", name, string(raw))
		}
	}
}

// TestFirstProofAndPairedAB_HubGemini exercises the Hub WebSocket voice handler
// end-to-end against a real enttest store, real delegate.Handlers, and the
// offline mock Gemini Live server with EnforcePreSendGround=true and both
// autoTurns=false and autoTurns=true (design §6.1, §6.2; amendment 1;
// ptone/scion#12555).
func TestFirstProofAndPairedAB_HubGemini(t *testing.T) {
	for _, autoTurns := range []bool{false, true} {
		label := "autoTurns_false"
		if autoTurns {
			label = "autoTurns_true"
		}

		t.Run("CaseA_UnavailableFailsClosedThenUIGestureSends_"+label, func(t *testing.T) {
			mock := newMockGeminiServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns
			sink := newHubTestDraftSink()

			aliceID := uuid.NewString()
			_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
			_, _, agCanary := seedIntEntity(t, hub.st, aliceID, "canary-proj", "canary-zebra")
			hub.setAllowed(aliceID, agBuild.ID, true)
			hub.setAllowed(aliceID, agCanary.ID, true)

			pcmClear := []byte{0xC1, 0xC2, 0xC3, 0xC4, 0xC5, 0xC6, 0xC7, 0xC8, 0x01, 0x02}
			mock.registerPCMRoute(pcmClear, mockRoute{
				targetHint:      "build",
				projectHint:     "atlas",
				body:            "the test passed",
				inputTranscript: "Tell Build in Atlas the test passed",
				evidenceMode:    providertest.EvidenceBeforeTool,
			})

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeGemini
			cfg.EnforcePreSendGround = true
			cfg.DraftSink = sink
			cfg.MaxProviderTurnsPerMinute = 120
			cfg.MaxProviderTurnsBurst = 30
			cfg.Gemini = GeminiProviderConfig{
				EndpointURL:             mock.wsURL(),
				CredentialLookup:        gemini.StaticCredentialLookup("offline-test-key"),
				AllowInsecureLoopbackWS: true,
			}
			handler := NewHandler(hub, cfg)
			srv := httptest.NewServer(handler)
			defer srv.Close()

			conn, ready := dialVoiceWS(t, srv.URL, aliceID)
			defer func() { _ = conn.Close() }()

			sendPCMUtterance(t, conn, ready.Epoch, "u_clear", 1, pcmClear, voiceproto.InputDispositionCommit)
			msgs := drainWSForBlockedTurn(t, conn, 350*time.Millisecond)

			// Gemini evidence is Unavailable on every turn (amendment 1):
			// speech fails closed with 0 dispatches, 0 drafts, and no leaked names.
			assertNoNameInWSMessages(t, msgs, "build", "atlas", "canary-zebra")
			assert.Empty(t, sink.Proposals(), "Unavailable Gemini speech must not create a named draft")
			hub.mu.Lock()
			assert.Empty(t, hub.dispatched, "Unavailable Gemini speech must produce 0 dispatches")
			assert.Empty(t, hub.dispatchSnaps)
			hub.mu.Unlock()
			mock.promptCapture.AssertPromptHygiene(t, "canary-zebra")

			// Demonstrate one supported send via ui_gesture origin on the live Hub session.
			sess := lookupTestSession(t, handler, ready.SessionID)
			ident, hasIdent := handler.Registry().SessionIdentity(ready.SessionID)
			require.True(t, hasIdent, "active session must hold live identity")
			resolved, err := hub.ResolveDelegateTarget(context.Background(), AuthSnapshot{UserID: aliceID, Identity: ident}, voiceproto.ResolveTargetRequest{
				TargetHint:  "build",
				ProjectHint: "atlas",
			})
			require.NoError(t, err)
			require.NotNil(t, resolved.Target)

			out, err := sess.GuardedSend(context.Background(), voiceproto.SendInput{
				Origin:            ground.OriginUIGesture,
				TurnEpoch:         ready.Epoch,
				RequestID:         "req_gemini_ui_1",
				ActionID:          "act_gemini_ui_1",
				Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				PinnedAgentID:     resolved.Target.AgentID,
				PinnedFingerprint: resolved.Target.Fingerprint,
			})
			require.NoError(t, err)
			assert.Equal(t, voiceproto.SendOutcomeDispatched, out.Kind)
			require.NotNil(t, out.ToolResult)
			assert.Equal(t, voiceproto.ToolOutcomeAccepted, out.ToolResult.Outcome)
			assert.Equal(t, "act_gemini_ui_1", out.ToolResult.ActionID)

			hub.mu.Lock()
			assert.Len(t, hub.dispatched, 1, "ui_gesture must produce exactly 1 dispatch")
			assert.Len(t, hub.dispatchSnaps, 1)
			hub.mu.Unlock()
		})

		t.Run("CaseB_UnsupportedNoIntent_"+label, func(t *testing.T) {
			mock := newMockGeminiServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns
			sink := newHubTestDraftSink()

			aliceID := uuid.NewString()
			_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
			_, _, agCanary := seedIntEntity(t, hub.st, aliceID, "canary-proj", "canary-zebra")
			hub.setAllowed(aliceID, agBuild.ID, true)
			hub.setAllowed(aliceID, agCanary.ID, true)

			pcmUnsupported := []byte{0xD1, 0xD2, 0xD3, 0xD4, 0xD5, 0xD6, 0xD7, 0xD8, 0x01, 0x02}
			mock.registerPCMRoute(pcmUnsupported, mockRoute{
				targetHint:      "build",
				projectHint:     "atlas",
				body:            "the test passed",
				inputTranscript: "what a nice day",
				evidenceMode:    providertest.EvidenceBeforeTool,
			})

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeGemini
			cfg.EnforcePreSendGround = true
			cfg.DraftSink = sink
			cfg.MaxProviderTurnsPerMinute = 120
			cfg.MaxProviderTurnsBurst = 30
			cfg.Gemini = GeminiProviderConfig{
				EndpointURL:             mock.wsURL(),
				CredentialLookup:        gemini.StaticCredentialLookup("offline-test-key"),
				AllowInsecureLoopbackWS: true,
			}
			srv := httptest.NewServer(NewHandler(hub, cfg))
			defer srv.Close()

			conn, ready := dialVoiceWS(t, srv.URL, aliceID)
			defer func() { _ = conn.Close() }()

			sendPCMUtterance(t, conn, ready.Epoch, "u_unsup", 1, pcmUnsupported, voiceproto.InputDispositionCommit)
			msgs := drainWSForBlockedTurn(t, conn, 350*time.Millisecond)

			assertNoNameInWSMessages(t, msgs, "build", "atlas", "canary-zebra")
			assert.Empty(t, sink.Proposals())
			hub.mu.Lock()
			assert.Empty(t, hub.dispatched)
			assert.Empty(t, hub.dispatchSnaps)
			hub.mu.Unlock()
			mock.promptCapture.AssertPromptHygiene(t, "canary-zebra")
		})

		t.Run("CaseB_MissingEvidence_"+label, func(t *testing.T) {
			mock := newMockGeminiServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns
			sink := newHubTestDraftSink()

			aliceID := uuid.NewString()
			_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
			hub.setAllowed(aliceID, agBuild.ID, true)

			pcmMissing := []byte{0xE1, 0xE2, 0xE3, 0xE4, 0xE5, 0xE6, 0xE7, 0xE8, 0x01, 0x02}
			mock.registerPCMRoute(pcmMissing, mockRoute{
				targetHint:   "build",
				projectHint:  "atlas",
				body:         "the test passed",
				evidenceMode: providertest.EvidenceNever,
			})

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeGemini
			cfg.EnforcePreSendGround = true
			cfg.DraftSink = sink
			cfg.MaxProviderTurnsPerMinute = 120
			cfg.MaxProviderTurnsBurst = 30
			cfg.Gemini = GeminiProviderConfig{
				EndpointURL:             mock.wsURL(),
				CredentialLookup:        gemini.StaticCredentialLookup("offline-test-key"),
				AllowInsecureLoopbackWS: true,
			}
			srv := httptest.NewServer(NewHandler(hub, cfg))
			defer srv.Close()

			conn, ready := dialVoiceWS(t, srv.URL, aliceID)
			defer func() { _ = conn.Close() }()

			sendPCMUtterance(t, conn, ready.Epoch, "u_missing", 1, pcmMissing, voiceproto.InputDispositionCommit)
			msgs := drainWSForBlockedTurn(t, conn, 350*time.Millisecond)

			assertNoNameInWSMessages(t, msgs, "build", "atlas")
			assert.Empty(t, sink.Proposals())
			hub.mu.Lock()
			assert.Empty(t, hub.dispatched)
			assert.Empty(t, hub.dispatchSnaps)
			hub.mu.Unlock()
			mock.promptCapture.AssertPromptHygiene(t, "build")
		})
	}
}

// TestFirstProofAndPairedAB_HubOpenAI is the OpenAI Realtime Hub-WS mirror of
// TestFirstProofAndPairedAB_HubGemini (design §6.1, §6.2; amendment 1;
// ptone/scion#12555):
//   - CaseA_GroundedDraftThenConfirm: item_id-bound final evidence produces
//     1 Draft via DraftSink and 0 automatic dispatches; explicit
//     OriginDraftConfirmed produces exactly 1 Hub dispatch.
//   - CaseB_UnsupportedNoIntent: unrelated final evidence -> 0 dispatches,
//     0 drafts, zero recipient names leaked.
//   - CaseB_MissingEvidence: no input transcription -> 0 dispatches, 0 drafts,
//     zero recipient names leaked.
func TestFirstProofAndPairedAB_HubOpenAI(t *testing.T) {
	for _, autoTurns := range []bool{false, true} {
		label := "autoTurns_false"
		if autoTurns {
			label = "autoTurns_true"
		}

		t.Run("CaseA_GroundedDraftThenConfirm_"+label, func(t *testing.T) {
			mock := newMockOpenAIServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns
			sink := newHubTestDraftSink()

			aliceID := uuid.NewString()
			_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
			_, _, agCanary := seedIntEntity(t, hub.st, aliceID, "canary-proj", "canary-zebra")
			hub.setAllowed(aliceID, agBuild.ID, true)
			hub.setAllowed(aliceID, agCanary.ID, true)

			pcmClear := []byte{0xC1, 0xC2, 0xC3, 0xC4, 0xC5, 0xC6, 0xC7, 0xC8, 0x11, 0x12}
			mock.registerPCMRoute(pcmClear, mockOpenAIRoute{
				targetHint:      "build",
				projectHint:     "atlas",
				body:            "the test passed",
				inputTranscript: "Tell Build in Atlas the test passed",
				evidenceMode:    providertest.EvidenceBeforeTool,
			})

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeOpenAI
			cfg.EnforcePreSendGround = true
			cfg.DraftSink = sink
			cfg.MaxProviderTurnsPerMinute = 120
			cfg.MaxProviderTurnsBurst = 30
			cfg.OpenAI = OpenAIProviderConfig{
				EndpointURL:             mock.wsURL(),
				CredentialLookup:        openai.StaticCredentialLookup("offline-test-key"),
				AllowInsecureLoopbackWS: true,
			}
			handler := NewHandler(hub, cfg)
			srv := httptest.NewServer(handler)
			defer srv.Close()

			conn, ready := dialVoiceWS(t, srv.URL, aliceID)
			defer func() { _ = conn.Close() }()

			sendPCMUtterance(t, conn, ready.Epoch, "u_oa_clear", 1, pcmClear, voiceproto.InputDispositionCommit)

			var proposal voiceproto.DraftProposal
			select {
			case proposal = <-sink.created:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for grounded DraftProposal on OpenAI Hub-WS")
			}

			assert.Equal(t, agBuild.ID, proposal.Target.AgentID)
			assert.Equal(t, "the test passed", proposal.Body)
			assert.Equal(t, ground.ReasonVerbatimMatch, proposal.Reason)
			assert.NotEmpty(t, proposal.Target.Fingerprint)

			// Draft-confirm-only: zero automatic speech dispatches before confirmation.
			hub.mu.Lock()
			assert.Empty(t, hub.dispatched, "grounded speech must not auto-dispatch before confirmation")
			assert.Empty(t, hub.dispatchSnaps)
			hub.mu.Unlock()
			mock.promptCapture.AssertPromptHygiene(t, "canary-zebra")

			// Explicit draft confirmation -> exactly 1 Hub dispatch.
			sess := lookupTestSession(t, handler, ready.SessionID)
			confirmIn, err := voiceproto.NewDraftConfirmedSendInput(voiceproto.DraftConfirmedSendRequest{
				TurnEpoch: ready.Epoch,
				RequestID: "req_oa_confirm_1",
				ActionID:  "act_oa_confirm_1",
				DraftRef: voiceproto.DraftRef{
					DraftID:   "draft_0001",
					SessionID: ready.SessionID,
					RequestID: "req_oa_confirm_1",
					Revision:  1,
				},
				PinnedAgentID:     proposal.Target.AgentID,
				PinnedFingerprint: proposal.Target.Fingerprint,
				Body:              proposal.Body,
			})
			require.NoError(t, err)
			out, err := sess.GuardedSend(context.Background(), confirmIn)
			require.NoError(t, err)
			assert.Equal(t, voiceproto.SendOutcomeDispatched, out.Kind)
			require.NotNil(t, out.ToolResult)
			assert.Equal(t, voiceproto.ToolOutcomeAccepted, out.ToolResult.Outcome)
			assert.Equal(t, "act_oa_confirm_1", out.ToolResult.ActionID)

			hub.mu.Lock()
			assert.Len(t, hub.dispatched, 1, "confirmed draft must produce exactly 1 dispatch")
			assert.Len(t, hub.dispatchSnaps, 1)
			hub.mu.Unlock()
		})

		t.Run("CaseB_UnsupportedNoIntent_"+label, func(t *testing.T) {
			mock := newMockOpenAIServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns
			sink := newHubTestDraftSink()

			aliceID := uuid.NewString()
			_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
			_, _, agCanary := seedIntEntity(t, hub.st, aliceID, "canary-proj", "canary-zebra")
			hub.setAllowed(aliceID, agBuild.ID, true)
			hub.setAllowed(aliceID, agCanary.ID, true)

			pcmUnsupported := []byte{0xD1, 0xD2, 0xD3, 0xD4, 0xD5, 0xD6, 0xD7, 0xD8, 0x11, 0x12}
			mock.registerPCMRoute(pcmUnsupported, mockOpenAIRoute{
				targetHint:      "build",
				projectHint:     "atlas",
				body:            "the test passed",
				inputTranscript: "what a nice day",
				evidenceMode:    providertest.EvidenceBeforeTool,
			})

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeOpenAI
			cfg.EnforcePreSendGround = true
			cfg.DraftSink = sink
			cfg.MaxProviderTurnsPerMinute = 120
			cfg.MaxProviderTurnsBurst = 30
			cfg.OpenAI = OpenAIProviderConfig{
				EndpointURL:             mock.wsURL(),
				CredentialLookup:        openai.StaticCredentialLookup("offline-test-key"),
				AllowInsecureLoopbackWS: true,
			}
			srv := httptest.NewServer(NewHandler(hub, cfg))
			defer srv.Close()

			conn, ready := dialVoiceWS(t, srv.URL, aliceID)
			defer func() { _ = conn.Close() }()

			sendPCMUtterance(t, conn, ready.Epoch, "u_oa_unsup", 1, pcmUnsupported, voiceproto.InputDispositionCommit)
			msgs := drainWSForBlockedTurn(t, conn, 350*time.Millisecond)

			assertNoNameInWSMessages(t, msgs, "build", "atlas", "canary-zebra")
			assert.Empty(t, sink.Proposals())
			hub.mu.Lock()
			assert.Empty(t, hub.dispatched)
			assert.Empty(t, hub.dispatchSnaps)
			hub.mu.Unlock()
			mock.promptCapture.AssertPromptHygiene(t, "canary-zebra")
		})

		t.Run("CaseB_MissingEvidence_"+label, func(t *testing.T) {
			mock := newMockOpenAIServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns
			sink := newHubTestDraftSink()

			aliceID := uuid.NewString()
			_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
			hub.setAllowed(aliceID, agBuild.ID, true)

			pcmMissing := []byte{0xE1, 0xE2, 0xE3, 0xE4, 0xE5, 0xE6, 0xE7, 0xE8, 0x11, 0x12}
			mock.registerPCMRoute(pcmMissing, mockOpenAIRoute{
				targetHint:   "build",
				projectHint:  "atlas",
				body:         "the test passed",
				evidenceMode: providertest.EvidenceNever,
			})

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeOpenAI
			cfg.EnforcePreSendGround = true
			cfg.DraftSink = sink
			cfg.MaxProviderTurnsPerMinute = 120
			cfg.MaxProviderTurnsBurst = 30
			cfg.OpenAI = OpenAIProviderConfig{
				EndpointURL:             mock.wsURL(),
				CredentialLookup:        openai.StaticCredentialLookup("offline-test-key"),
				AllowInsecureLoopbackWS: true,
			}
			srv := httptest.NewServer(NewHandler(hub, cfg))
			defer srv.Close()

			conn, ready := dialVoiceWS(t, srv.URL, aliceID)
			defer func() { _ = conn.Close() }()

			sendPCMUtterance(t, conn, ready.Epoch, "u_oa_missing", 1, pcmMissing, voiceproto.InputDispositionCommit)
			msgs := drainWSForBlockedTurn(t, conn, 350*time.Millisecond)

			assertNoNameInWSMessages(t, msgs, "build", "atlas")
			assert.Empty(t, sink.Proposals())
			hub.mu.Lock()
			assert.Empty(t, hub.dispatched)
			assert.Empty(t, hub.dispatchSnaps)
			hub.mu.Unlock()
			mock.promptCapture.AssertPromptHygiene(t, "build")
		})
	}
}
