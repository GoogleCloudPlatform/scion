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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

func dialVoiceWSWithCaps(t *testing.T, serverURL, userID, sessionID string, caps []string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/api/v1/voice/ws"
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+userID)
	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1}}
	conn, resp, err := d.Dial(wsURL, hdr)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = conn.Close() })

	hello := voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		SessionID:    sessionID,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: caps,
	}
	rawHello, err := voiceproto.MarshalMessage(hello)
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, rawHello))

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, rawReady, err := conn.ReadMessage()
	require.NoError(t, err)
	msg, err := voiceproto.UnmarshalMessage(rawReady)
	require.NoError(t, err)
	ready, ok := msg.(voiceproto.SessionReadyMessage)
	require.True(t, ok, "expected session.ready, got %T", msg)
	return conn, ready
}

func sendWSControl(t *testing.T, conn *websocket.Conn, msg voiceproto.Message) {
	t.Helper()
	raw, err := voiceproto.MarshalMessage(msg)
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, raw))
}

func readUntilDraftState(t *testing.T, conn *websocket.Conn, wantState voiceproto.DraftState, timeout time.Duration) (voiceproto.DraftUpdateMessage, []voiceproto.Message) {
	t.Helper()
	var seen []voiceproto.Message
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, payload, err := conn.ReadMessage()
		require.NoError(t, err, "timed out waiting for draft state %q; seen=%+v", wantState, seen)
		if mt != websocket.TextMessage {
			continue
		}
		m, err := voiceproto.UnmarshalMessage(payload)
		require.NoError(t, err)
		seen = append(seen, m)
		if du, ok := m.(voiceproto.DraftUpdateMessage); ok && du.State == wantState {
			return du, seen
		}
	}
	t.Fatalf("did not receive draft.update(state=%q) within %v; seen=%+v", wantState, timeout, seen)
	return voiceproto.DraftUpdateMessage{}, seen
}

func readUntilToolResultAction(t *testing.T, conn *websocket.Conn, wantActionID string, timeout time.Duration) (voiceproto.ToolResultMessage, []voiceproto.Message) {
	t.Helper()
	var seen []voiceproto.Message
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, payload, err := conn.ReadMessage()
		require.NoError(t, err, "timed out waiting for tool.result(action_id=%q); seen=%+v", wantActionID, seen)
		if mt != websocket.TextMessage {
			continue
		}
		m, err := voiceproto.UnmarshalMessage(payload)
		require.NoError(t, err)
		seen = append(seen, m)
		if tr, ok := m.(voiceproto.ToolResultMessage); ok && tr.ActionID == wantActionID {
			return tr, seen
		}
	}
	t.Fatalf("did not receive tool.result(action_id=%q) within %v; seen=%+v", wantActionID, timeout, seen)
	return voiceproto.ToolResultMessage{}, seen
}

func commitAudioTurnWS(t *testing.T, conn *websocket.Conn, epoch uint64, uttID string, streamID uint32, pcm []byte) {
	t.Helper()
	sendPCMUtterance(t, conn, epoch, uttID, streamID, pcm, voiceproto.InputDispositionCommit)
}

// TestHubWS_OpenAI_DraftEditSendTwoTabsAndLegacy exercises the full Hub
// WebSocket draft protocol against the offline OpenAI Realtime mock with
// EnforcePreSendGround=true.
func TestHubWS_OpenAI_DraftEditSendTwoTabsAndLegacy(t *testing.T) {
	mock := newMockOpenAIServer(t)
	hub := newIntegratedHubDeps(t)
	hub.autoTurns = true

	aliceID := uuid.NewString()
	_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
	hub.setAllowed(aliceID, agBuild.ID, true)

	pcmClear := []byte{0xD1, 0xD2, 0xD3, 0xD4, 0xD5, 0xD6, 0xD7, 0xD8, 0x01, 0x02}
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
	cfg.OpenAI = OpenAIProviderConfig{
		EndpointURL:             mock.wsURL(),
		Model:                   openai.DefaultModel,
		AllowInsecureLoopbackWS: true,
		CredentialLookup:        func(ctx context.Context) (string, error) { return "test-openai-key", nil },
	}
	h := NewHandler(hub, cfg)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Tab A negotiates draft + auto_turns.
	connA, readyA := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft, voiceproto.CapabilityAutoTurns})
	require.True(t, readyA.Draft, "session.ready must grant draft capability")
	require.True(t, readyA.AutoTurns, "session.ready must preserve auto_turns negotiation")

	// Grounded speech -> draft.update(state="draft"), 0 dispatches.
	commitAudioTurnWS(t, connA, readyA.Epoch, "utt_oa_1", 1, pcmClear)
	d1, _ := readUntilDraftState(t, connA, voiceproto.DraftStateDraft, 5*time.Second)
	assert.Equal(t, 1, d1.Revision)
	assert.NotEmpty(t, d1.Token)
	assert.Empty(t, hub.dispatched, "draft creation must produce 0 dispatches")

	// Tab B (foreign session) tries to Send Tab A's draft -> unknown_draft, 0 dispatches.
	connB, readyB := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
	sendWSControl(t, connB, voiceproto.DraftActionMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeDraftAction,
		Epoch:    readyB.Epoch,
		DraftID:  d1.DraftID,
		Revision: d1.Revision,
		Token:    d1.Token,
		ActionID: "act_foreign_ws",
		Action:   voiceproto.DraftActionSend,
	})
	rejB, _ := readUntilDraftState(t, connB, voiceproto.DraftStateCanceled, 5*time.Second)
	require.NotNil(t, rejB.LastAction)
	assert.Equal(t, voiceproto.DraftRejectUnknownDraft, rejB.LastAction.Code)
	assert.Empty(t, hub.dispatched)

	// Tab A edits body -> revision 2, new token.
	sendWSControl(t, connA, voiceproto.DraftActionMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeDraftAction,
		Epoch:    readyA.Epoch,
		DraftID:  d1.DraftID,
		Revision: d1.Revision,
		Token:    d1.Token,
		ActionID: "act_edit_ws",
		Action:   voiceproto.DraftActionEdit,
		Body:     "all 42 tests passed",
	})
	d2, _ := readUntilDraftState(t, connA, voiceproto.DraftStateDraft, 5*time.Second)
	assert.Equal(t, 2, d2.Revision)
	assert.NotEqual(t, d1.Token, d2.Token)
	assert.Equal(t, "all 42 tests passed", d2.Body)

	// Tab A sends revision 2 -> accepted, 1 dispatch, action_id echoed.
	sendWSControl(t, connA, voiceproto.DraftActionMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeDraftAction,
		Epoch:    readyA.Epoch,
		DraftID:  d2.DraftID,
		Revision: d2.Revision,
		Token:    d2.Token,
		ActionID: "act_send_ws",
		Action:   voiceproto.DraftActionSend,
	})
	accepted, msgs := readUntilDraftState(t, connA, voiceproto.DraftStateAccepted, 5*time.Second)
	assert.NotEmpty(t, accepted.MessageID)
	require.Len(t, hub.dispatched, 1)
	var sawEcho bool
	for _, m := range msgs {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok && tr.ActionID == "act_send_ws" && tr.Outcome == voiceproto.ToolOutcomeAccepted {
			sawEcho = true
		}
	}
	if !sawEcho {
		tr, _ := readUntilToolResultAction(t, connA, "act_send_ws", 5*time.Second)
		assert.Equal(t, voiceproto.ToolOutcomeAccepted, tr.Outcome)
		sawEcho = true
	}
	assert.True(t, sawEcho, "expected tool.result echoing action_id=act_send_ws")

	// Legacy peer (no draft capability) -> session.ready omits draft; draft.action fails closed.
	connLegacy, readyLegacy := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", nil)
	assert.False(t, readyLegacy.Draft)
	sendWSControl(t, connLegacy, voiceproto.DraftActionMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeDraftAction,
		Epoch:    readyLegacy.Epoch,
		ActionID: "act_legacy",
		Action:   voiceproto.DraftActionCompose,
		AgentID:  agBuild.ID,
		Body:     "nope",
	})
	_ = connLegacy.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, rawErr, err := connLegacy.ReadMessage()
	require.NoError(t, err)
	errMsg, err := voiceproto.UnmarshalMessage(rawErr)
	require.NoError(t, err)
	se, ok := errMsg.(voiceproto.SessionErrorMessage)
	require.True(t, ok, "expected session.error on ungranted draft.action, got %T", errMsg)
	assert.Equal(t, voiceproto.ErrCodeInvalidMessage, se.Code)
}

// TestHubWS_Gemini_BlankComposerOfferAndSubmit exercises the amendment-1
// Gemini missing-evidence blank composer path end-to-end over the Hub WS:
// model-only proposal -> content-free composer offer (zero model name/text) ->
// user-initiated compose action (origin=ui_gesture via guardedSend) -> 1 send,
// counted separately from drafts.
func TestHubWS_Gemini_BlankComposerOfferAndSubmit(t *testing.T) {
	mock := newMockGeminiServer(t)
	hub := newIntegratedHubDeps(t)

	aliceID := uuid.NewString()
	_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
	hub.setAllowed(aliceID, agBuild.ID, true)

	pcmGemini := []byte{0xE1, 0xE2, 0xE3, 0xE4, 0xE5, 0xE6, 0xE7, 0xE8, 0x03, 0x04}
	mock.registerPCMRoute(pcmGemini, mockRoute{
		targetHint:      "build",
		projectHint:     "atlas",
		body:            "secret model guess",
		inputTranscript: "Tell Build in Atlas secret model guess",
		evidenceMode:    providertest.EvidenceBeforeTool,
	})

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.EnforcePreSendGround = true
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             mock.wsURL(),
		Model:                   gemini.DefaultModel,
		AllowInsecureLoopbackWS: true,
		CredentialLookup:        func(ctx context.Context) (string, error) { return "test-gemini-key", nil },
	}
	h := NewHandler(hub, cfg)
	srv := httptest.NewServer(h)
	defer srv.Close()

	conn, ready := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
	require.True(t, ready.Draft)

	// Gemini turn -> Unavailable evidence -> content-free composer offer, 0 dispatches.
	commitAudioTurnWS(t, conn, ready.Epoch, "utt_gem_1", 1, pcmGemini)
	offer, _ := readUntilDraftState(t, conn, voiceproto.DraftStateComposer, 5*time.Second)
	assert.Empty(t, offer.RecipientLabel)
	assert.Empty(t, offer.ProjectLabel)
	assert.Empty(t, offer.Body)
	rawOffer, err := json.Marshal(offer)
	require.NoError(t, err)
	assert.NotContains(t, strings.ToLower(string(rawOffer)), "build")
	assert.NotContains(t, strings.ToLower(string(rawOffer)), "secret")
	assert.Empty(t, hub.dispatched)

	// User selects authorized recipient & types message in blank composer -> submits via Voice WS.
	sendWSControl(t, conn, voiceproto.DraftActionMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeDraftAction,
		Epoch:    ready.Epoch,
		DraftID:  offer.DraftID,
		ActionID: "act_gem_compose",
		Action:   voiceproto.DraftActionCompose,
		AgentID:  agBuild.ID,
		Body:     "User composed message to Build",
	})
	tr, _ := readUntilToolResultAction(t, conn, "act_gem_compose", 5*time.Second)
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, tr.Outcome)
	assert.NotEmpty(t, tr.MessageID)
	require.Len(t, hub.dispatched, 1)

	sess := lookupTestSession(t, h, ready.SessionID)
	c := sess.DraftCounters()
	assert.Equal(t, uint64(1), c.ComposerOffers)
	assert.Equal(t, uint64(1), c.UserComposedSends)
	assert.Equal(t, uint64(1), c.Dispatches)
	assert.Equal(t, uint64(0), c.DraftsCreated)
	assert.Equal(t, uint64(0), c.DraftsSent)
}

// TestHubWS_DefaultConfig_EnforcesBothProvidersAndDiscrepancy5 verifies the
// G4/G5 production default without manually setting EnforcePreSendGround=true:
//   - DefaultConfig() enforces pre-send grounding on Gemini (unbound ->
//     Unavailable -> blank composer offer for capable clients, legacy no-send
//     guidance for old peers, 0 dispatches until explicit user compose).
//   - DefaultConfig() enforces pre-send grounding on OpenAI (grounded speech ->
//     draft-confirm only, 0 dispatches until explicit Send; ungrounded -> 0
//     dispatches, 0 drafts).
//   - Discrepancy 5: SessionReadyMessage.Draft aligns with EnforcePreSendGround
//     at runtime (true when enforcing + client requests draft; false when
//     EnforcePreSendGround=false even if client requests draft; false for old
//     peers omitting draft).
func TestHubWS_DefaultConfig_EnforcesBothProvidersAndDiscrepancy5(t *testing.T) {
	t.Run("gemini_default_config_enforces_and_preserves_o5", func(t *testing.T) {
		hub := newIntegratedHubDeps(t)
		aliceID := uuid.NewString()
		_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
		hub.setAllowed(aliceID, agBuild.ID, true)
		mock := newMockGeminiServer(t)
		pcmGemini := []byte{0xD1, 0xD2, 0xD3, 0xD4, 0xD5, 0xD6, 0xD7, 0xD8, 0x05, 0x06}
		mock.registerPCMRoute(pcmGemini, mockRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "Model guessed body",
			inputTranscript: "Tell Build in Atlas hello",
			evidenceMode:    providertest.EvidenceBeforeTool,
		})

		// Use DefaultConfig() verbatim — do NOT set EnforcePreSendGround manually.
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeGemini
		cfg.Gemini = GeminiProviderConfig{
			EndpointURL:             mock.wsURL(),
			Model:                   gemini.DefaultModel,
			AllowInsecureLoopbackWS: true,
			CredentialLookup:        func(context.Context) (string, error) { return "test-gemini-key", nil },
		}
		h := NewHandler(hub, cfg)
		srv := httptest.NewServer(h)
		defer srv.Close()

		// Capable client: gets Draft=true, composer offer, 0 dispatches.
		connCap, readyCap := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
		require.True(t, readyCap.Draft, "enforcing Hub must grant draft to capable client")
		commitAudioTurnWS(t, connCap, readyCap.Epoch, "utt_def_gem_1", 1, pcmGemini)
		offer, _ := readUntilDraftState(t, connCap, voiceproto.DraftStateComposer, 5*time.Second)
		assert.Empty(t, offer.RecipientLabel)
		assert.Empty(t, offer.Body)
		assert.Empty(t, hub.dispatched, "unbound Gemini turn must produce 0 dispatches under DefaultConfig()")

		// Old peer (O5: no CapabilityDraft): gets Draft=false, legacy no-send clarification, 0 draft.update, 0 dispatches.
		connOld, readyOld := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", nil)
		require.False(t, readyOld.Draft, "O5: old peer without draft cap must not receive draft grant")
		commitAudioTurnWS(t, connOld, readyOld.Epoch, "utt_def_gem_old", 1, pcmGemini)
		seenCaption := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			_ = connOld.SetReadDeadline(deadline)
			mt, data, err := connOld.ReadMessage()
			if err != nil {
				break
			}
			if mt != websocket.TextMessage {
				continue
			}
			m, err := voiceproto.UnmarshalMessage(data)
			require.NoError(t, err)
			if _, isDraft := m.(voiceproto.DraftUpdateMessage); isDraft {
				t.Fatalf("old peer must never receive draft.update")
			}
			if capMsg, ok := m.(voiceproto.CaptionUpdateMessage); ok && strings.Contains(capMsg.Text, "Nothing sent") {
				seenCaption = true
				break
			}
		}
		assert.True(t, seenCaption, "old peer must receive legacy no-send clarification")
		assert.Empty(t, hub.dispatched)
	})

	t.Run("openai_default_config_draft_confirm_only", func(t *testing.T) {
		hub := newIntegratedHubDeps(t)
		aliceID := uuid.NewString()
		_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
		hub.setAllowed(aliceID, agBuild.ID, true)
		mock := newMockOpenAIServer(t)
		pcmClear := []byte{0xE1, 0xE2, 0xE3, 0xE4, 0xE5, 0xE6, 0xE7, 0xE8, 0x07, 0x08}
		pcmUngrounded := []byte{0xE9, 0xEA, 0xEB, 0xEC, 0xED, 0xEE, 0xEF, 0xF0, 0x09, 0x0A}
		mock.registerPCMRoute(pcmClear, mockOpenAIRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "the test passed",
			inputTranscript: "Tell Build in Atlas the test passed",
			evidenceMode:    providertest.EvidenceBeforeTool,
		})
		mock.registerPCMRoute(pcmUngrounded, mockOpenAIRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "hallucinated send",
			inputTranscript: "what a nice day",
			evidenceMode:    providertest.EvidenceBeforeTool,
		})

		// Use DefaultConfig() verbatim — do NOT set EnforcePreSendGround manually.
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeOpenAI
		cfg.OpenAI = OpenAIProviderConfig{
			EndpointURL:             mock.wsURL(),
			Model:                   openai.DefaultModel,
			AllowInsecureLoopbackWS: true,
			CredentialLookup:        func(context.Context) (string, error) { return "test-openai-key", nil },
		}
		h := NewHandler(hub, cfg)
		srv := httptest.NewServer(h)
		defer srv.Close()

		// Ungrounded speech -> 0 dispatches, 0 drafts.
		connUngrounded, readyUngrounded := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
		require.True(t, readyUngrounded.Draft)
		commitAudioTurnWS(t, connUngrounded, readyUngrounded.Epoch, "utt_def_oa_ungrounded", 1, pcmUngrounded)
		_ = drainWSForBlockedTurn(t, connUngrounded, 200*time.Millisecond)
		assert.Empty(t, hub.dispatched)

		// Grounded speech -> draft-confirm only (0 dispatches until explicit Send).
		conn, ready := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
		require.True(t, ready.Draft)
		commitAudioTurnWS(t, conn, ready.Epoch, "utt_def_oa_clear", 1, pcmClear)
		d, _ := readUntilDraftState(t, conn, voiceproto.DraftStateDraft, 5*time.Second)
		assert.Empty(t, hub.dispatched, "grounded speech must draft, never auto-dispatch")
		assert.Equal(t, agBuild.Name, d.RecipientLabel)

		// Explicit Send -> exactly 1 dispatch.
		sendWSControl(t, conn, voiceproto.DraftActionMessage{
			V:        voiceproto.ProtocolVersion,
			Type:     voiceproto.TypeDraftAction,
			Epoch:    ready.Epoch,
			DraftID:  d.DraftID,
			Revision: d.Revision,
			Token:    d.Token,
			ActionID: "act_def_oa_send",
			Action:   voiceproto.DraftActionSend,
		})
		accepted, _ := readUntilDraftState(t, conn, voiceproto.DraftStateAccepted, 5*time.Second)
		assert.Equal(t, "act_def_oa_send", accepted.LastAction.ActionID)
		require.Len(t, hub.dispatched, 1)
	})

	t.Run("discrepancy5_non_enforcing_hub_never_grants_draft", func(t *testing.T) {
		hub := newIntegratedHubDeps(t)
		aliceID := uuid.NewString()
		_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
		hub.setAllowed(aliceID, agBuild.ID, true)
		cfg := DefaultConfig()
		cfg.EnforcePreSendGround = false
		cfg.ProviderMode = ProviderModeSimulator
		h := NewHandler(hub, cfg)
		srv := httptest.NewServer(h)
		defer srv.Close()

		_, ready := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft, voiceproto.CapabilityAutoTurns})
		assert.False(t, ready.Draft, "non-enforcing Hub must never grant draft capability in session.ready")
		assert.False(t, ready.HasCapability(voiceproto.CapabilityDraft), "non-enforcing Hub must not include draft in capabilities")
	})
}
