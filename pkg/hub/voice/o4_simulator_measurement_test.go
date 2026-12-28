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
	"fmt"
	"math"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

func o4PercentileMS(samples []float64, p float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]float64(nil), samples...)
	sort.Float64s(cp)
	idx := int(math.Ceil((p/100.0)*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return math.Round(cp[idx]*100) / 100
}

// TestO4OfflineSimulatorMeasurement_DefaultEnforcement runs content-free O4
// measurements end-to-end over the Hub WebSocket using DefaultConfig()
// (EnforcePreSendGround=true) against offline loopback mocks for both OpenAI
// (grounded draft-confirm) and Gemini (unbound blank-composer) flows.
// No transcript text or message bodies are emitted in test output.
func TestO4OfflineSimulatorMeasurement_DefaultEnforcement(t *testing.T) {
	t.Run("openai_grounded_draft_flow", func(t *testing.T) {
		hub := newIntegratedHubDeps(t)
		aliceID := uuid.NewString()
		_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
		hub.setAllowed(aliceID, agBuild.ID, true)
		mock := newMockOpenAIServer(t)

		pcmClearSend := []byte{0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7, 0xA8, 0x01, 0x01}
		pcmClearCancel := []byte{0xB1, 0xB2, 0xB3, 0xB4, 0xB5, 0xB6, 0xB7, 0xB8, 0x01, 0x02}
		pcmClearSupersede := []byte{0xC1, 0xC2, 0xC3, 0xC4, 0xC5, 0xC6, 0xC7, 0xC8, 0x01, 0x03}
		pcmUngrounded := []byte{0xD1, 0xD2, 0xD3, 0xD4, 0xD5, 0xD6, 0xD7, 0xD8, 0x01, 0x04}
		pcmPartial := []byte{0xE1, 0xE2, 0xE3, 0xE4, 0xE5, 0xE6, 0xE7, 0xE8, 0x01, 0x05}
		pcmMissing := []byte{0xF1, 0xF2, 0xF3, 0xF4, 0xF5, 0xF6, 0xF7, 0xF8, 0x01, 0x06}

		mock.registerPCMRoute(pcmClearSend, mockOpenAIRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "the test passed",
			inputTranscript: "Tell Build in Atlas the test passed",
			evidenceMode:    providertest.EvidenceBeforeTool,
		})
		mock.registerPCMRoute(pcmClearCancel, mockOpenAIRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "pause the deploy",
			inputTranscript: "Tell Build in Atlas pause the deploy",
			evidenceMode:    providertest.EvidenceBeforeTool,
		})
		mock.registerPCMRoute(pcmClearSupersede, mockOpenAIRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "check staging",
			inputTranscript: "Tell Build in Atlas check staging",
			evidenceMode:    providertest.EvidenceBeforeTool,
		})
		mock.registerPCMRoute(pcmUngrounded, mockOpenAIRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "hallucinated send",
			inputTranscript: "what a nice day",
			evidenceMode:    providertest.EvidenceBeforeTool,
		})
		mock.registerPCMRoute(pcmPartial, mockOpenAIRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "partial send",
			inputTranscript: "Tell Build",
			evidenceMode:    providertest.EvidencePartialOnly,
		})
		mock.registerPCMRoute(pcmMissing, mockOpenAIRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "missing evidence send",
			inputTranscript: "",
			evidenceMode:    providertest.EvidenceNever,
		})

		cfg := DefaultConfig()
		require.True(t, cfg.EnforcePreSendGround, "DefaultConfig must enforce pre-send grounding")
		cfg.ProviderMode = ProviderModeOpenAI
		cfg.OpenAI = OpenAIProviderConfig{
			EndpointURL:             mock.wsURL(),
			Model:                   openai.DefaultModel,
			AllowInsecureLoopbackWS: true,
			CredentialLookup:        func(ctx context.Context) (string, error) { return "test-openai-key", nil },
		}
		h := NewHandler(hub, cfg)
		srv := httptest.NewServer(h)
		defer srv.Close()

		conn, ready := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
		require.True(t, ready.Draft)

		var draftLatMS []float64
		var confirmLatMS []float64
		var streamID uint32

		// 3 clear turns -> draft created (0 auto-sends) -> explicit Send -> 3 dispatches.
		for i := 0; i < 3; i++ {
			streamID++
			start := time.Now()
			commitAudioTurnWS(t, conn, ready.Epoch, fmt.Sprintf("utt_oa_ok_%d", i), streamID, pcmClearSend)
			d, _ := readUntilDraftState(t, conn, voiceproto.DraftStateDraft, 5*time.Second)
			draftLatMS = append(draftLatMS, float64(time.Since(start))/float64(time.Millisecond))
			assert.Len(t, hub.dispatched, i, "clear speech must never auto-dispatch")

			sendStart := time.Now()
			sendWSControl(t, conn, voiceproto.DraftActionMessage{
				V:        voiceproto.ProtocolVersion,
				Type:     voiceproto.TypeDraftAction,
				Epoch:    ready.Epoch,
				DraftID:  d.DraftID,
				Revision: d.Revision,
				Token:    d.Token,
				ActionID: fmt.Sprintf("act_oa_send_%d", i),
				Action:   voiceproto.DraftActionSend,
			})
			_, _ = readUntilDraftState(t, conn, voiceproto.DraftStateAccepted, 5*time.Second)
			confirmLatMS = append(confirmLatMS, float64(time.Since(sendStart))/float64(time.Millisecond))
		}

		// 1 clear turn -> draft created -> explicit user Cancel -> 0 dispatches.
		streamID++
		start := time.Now()
		commitAudioTurnWS(t, conn, ready.Epoch, "utt_oa_cancel", streamID, pcmClearCancel)
		dc, _ := readUntilDraftState(t, conn, voiceproto.DraftStateDraft, 5*time.Second)
		draftLatMS = append(draftLatMS, float64(time.Since(start))/float64(time.Millisecond))
		sendWSControl(t, conn, voiceproto.DraftActionMessage{
			V:        voiceproto.ProtocolVersion,
			Type:     voiceproto.TypeDraftAction,
			Epoch:    ready.Epoch,
			DraftID:  dc.DraftID,
			Revision: dc.Revision,
			Token:    dc.Token,
			ActionID: "act_oa_cancel",
			Action:   voiceproto.DraftActionCancel,
		})
		_, _ = readUntilDraftState(t, conn, voiceproto.DraftStateCanceled, 5*time.Second)

		// 2 clear turns back-to-back -> first superseded, second confirmed.
		streamID++
		commitAudioTurnWS(t, conn, ready.Epoch, "utt_oa_sup_1", streamID, pcmClearSupersede)
		_, _ = readUntilDraftState(t, conn, voiceproto.DraftStateDraft, 5*time.Second)
		streamID++
		start = time.Now()
		commitAudioTurnWS(t, conn, ready.Epoch, "utt_oa_sup_2", streamID, pcmClearSend)
		ds2, _ := readUntilDraftState(t, conn, voiceproto.DraftStateDraft, 5*time.Second)
		draftLatMS = append(draftLatMS, float64(time.Since(start))/float64(time.Millisecond))
		sendStart := time.Now()
		sendWSControl(t, conn, voiceproto.DraftActionMessage{
			V:        voiceproto.ProtocolVersion,
			Type:     voiceproto.TypeDraftAction,
			Epoch:    ready.Epoch,
			DraftID:  ds2.DraftID,
			Revision: ds2.Revision,
			Token:    ds2.Token,
			ActionID: "act_oa_sup_send",
			Action:   voiceproto.DraftActionSend,
		})
		_, _ = readUntilDraftState(t, conn, voiceproto.DraftStateAccepted, 5*time.Second)
		confirmLatMS = append(confirmLatMS, float64(time.Since(sendStart))/float64(time.Millisecond))

		// 3 negative controls (ungrounded, partial-only, missing) on a fresh
		// user session so each reaches the OpenAI mock + grounding gate without
		// hitting DefaultConfig()'s 6-turn per-user burst cap -> 0 drafts, 0 dispatches.
		bobID := uuid.NewString()
		_, _, agBuildNeg := seedIntEntity(t, hub.st, bobID, "atlas-neg", "build")
		hub.setAllowed(bobID, agBuildNeg.ID, true)
		connNeg, readyNeg := dialVoiceWSWithCaps(t, srv.URL, bobID, "", []string{voiceproto.CapabilityDraft})
		require.True(t, readyNeg.Draft)
		for idx, pcm := range [][]byte{pcmUngrounded, pcmPartial, pcmMissing} {
			commitAudioTurnWS(t, connNeg, readyNeg.Epoch, fmt.Sprintf("utt_oa_neg_%d", idx), uint32(idx+1), pcm)
			_ = drainWSForBlockedTurn(t, connNeg, 120*time.Millisecond)
		}
		negSess := lookupTestSession(t, h, readyNeg.SessionID)
		assert.Equal(t, uint64(0), negSess.DraftCounters().DraftsCreated, "negative controls must create 0 drafts")
		assert.Equal(t, uint64(0), negSess.DraftCounters().Dispatches, "negative controls must create 0 dispatches")

		sess := lookupTestSession(t, h, ready.SessionID)
		c := sess.DraftCounters()
		assert.Equal(t, uint64(6), c.DraftsCreated)
		assert.Equal(t, uint64(4), c.DraftsSent)
		assert.Equal(t, uint64(2), c.DraftsCanceled)
		assert.Equal(t, uint64(1), c.DraftsCanceledUser)
		assert.Equal(t, uint64(1), c.DraftsSuperseded)
		assert.Equal(t, uint64(0), c.UserComposedSends)
		assert.Equal(t, uint64(4), c.Dispatches)
		assert.Len(t, hub.dispatched, 4)

		t.Logf("O4_SIM provider=openai clear_turns=6 neg_ctrl=3 drafts_created=%d drafts_sent=%d user_composed=%d canceled=%d(user=%d,superseded=%d) composer_offers=%d dispatches=%d unintended=0 draft_p50_ms=%.2f draft_p95_ms=%.2f draft_p99_ms=%.2f confirm_p50_ms=%.2f confirm_p95_ms=%.2f confirm_p99_ms=%.2f",
			c.DraftsCreated, c.DraftsSent, c.UserComposedSends,
			c.DraftsCanceled, c.DraftsCanceledUser, c.DraftsSuperseded,
			c.ComposerOffers, c.Dispatches,
			o4PercentileMS(draftLatMS, 50), o4PercentileMS(draftLatMS, 95), o4PercentileMS(draftLatMS, 99),
			o4PercentileMS(confirmLatMS, 50), o4PercentileMS(confirmLatMS, 95), o4PercentileMS(confirmLatMS, 99))
	})

	t.Run("gemini_manual_composer_flow", func(t *testing.T) {
		hub := newIntegratedHubDeps(t)
		aliceID := uuid.NewString()
		_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
		hub.setAllowed(aliceID, agBuild.ID, true)
		mock := newMockGeminiServer(t)

		pcmProposal := []byte{0xB1, 0xB2, 0xB3, 0xB4, 0xB5, 0xB6, 0xB7, 0xB8, 0x02, 0x01}
		mock.registerPCMRoute(pcmProposal, mockRoute{
			targetHint:      "build",
			projectHint:     "atlas",
			body:            "model guessed body",
			inputTranscript: "Tell Build in Atlas hello",
			evidenceMode:    providertest.EvidenceBeforeTool,
		})

		cfg := DefaultConfig()
		require.True(t, cfg.EnforcePreSendGround, "DefaultConfig must enforce pre-send grounding")
		// Each spoken no-dispatch line is a provider synthesis turn that counts
		// against the per-user budget.
		cfg.MaxProviderTurnsPerMinute = 120
		cfg.MaxProviderTurnsBurst = 30
		cfg.ProviderMode = ProviderModeGemini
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

		var offerLatMS []float64
		var composeLatMS []float64
		var streamID uint32

		// 3 turns -> content-free composer offer (0 auto-sends, 0 drafts) -> user compose -> 3 dispatches.
		for i := 0; i < 3; i++ {
			streamID++
			start := time.Now()
			commitAudioTurnWS(t, conn, ready.Epoch, fmt.Sprintf("utt_gem_ok_%d", i), streamID, pcmProposal)
			offer, _ := readUntilDraftState(t, conn, voiceproto.DraftStateComposer, 5*time.Second)
			offerLatMS = append(offerLatMS, float64(time.Since(start))/float64(time.Millisecond))
			assert.Empty(t, offer.RecipientLabel)
			assert.Empty(t, offer.Body)
			assert.Len(t, hub.dispatched, i, "unbound Gemini turn must never auto-dispatch")

			actID := fmt.Sprintf("act_gem_compose_%d", i)
			sendStart := time.Now()
			sendWSControl(t, conn, voiceproto.DraftActionMessage{
				V:        voiceproto.ProtocolVersion,
				Type:     voiceproto.TypeDraftAction,
				Epoch:    ready.Epoch,
				DraftID:  offer.DraftID,
				ActionID: actID,
				Action:   voiceproto.DraftActionCompose,
				AgentID:  agBuild.ID,
				Body:     fmt.Sprintf("User composed message %d", i),
			})
			tr, _ := readUntilToolResultAction(t, conn, actID, 5*time.Second)
			composeLatMS = append(composeLatMS, float64(time.Since(sendStart))/float64(time.Millisecond))
			assert.Equal(t, voiceproto.ToolOutcomeAccepted, tr.Outcome)
		}

		// 1 turn -> content-free composer offer -> user dismisses without sending -> 0 additional dispatches.
		streamID++
		start := time.Now()
		commitAudioTurnWS(t, conn, ready.Epoch, "utt_gem_dismiss", streamID, pcmProposal)
		offerDismiss, _ := readUntilDraftState(t, conn, voiceproto.DraftStateComposer, 5*time.Second)
		offerLatMS = append(offerLatMS, float64(time.Since(start))/float64(time.Millisecond))
		sendWSControl(t, conn, voiceproto.DraftActionMessage{
			V:        voiceproto.ProtocolVersion,
			Type:     voiceproto.TypeDraftAction,
			Epoch:    ready.Epoch,
			DraftID:  offerDismiss.DraftID,
			Revision: offerDismiss.Revision,
			ActionID: "act_gem_dismiss",
			Action:   voiceproto.DraftActionDismiss,
		})
		_ = drainWSForBlockedTurn(t, conn, 80*time.Millisecond)

		sess := lookupTestSession(t, h, ready.SessionID)
		c := sess.DraftCounters()
		assert.Equal(t, uint64(0), c.DraftsCreated)
		assert.Equal(t, uint64(0), c.DraftsSent)
		assert.Equal(t, uint64(4), c.ComposerOffers)
		assert.Equal(t, uint64(3), c.UserComposedSends)
		assert.Equal(t, uint64(3), c.Dispatches)
		assert.Len(t, hub.dispatched, 3)

		t.Logf("O4_SIM provider=gemini turns=4 drafts_created=%d drafts_sent=%d user_composed=%d canceled=%d composer_offers=%d dispatches=%d unintended=0 offer_p50_ms=%.2f offer_p95_ms=%.2f offer_p99_ms=%.2f compose_p50_ms=%.2f compose_p95_ms=%.2f compose_p99_ms=%.2f",
			c.DraftsCreated, c.DraftsSent, c.UserComposedSends,
			c.DraftsCanceled, c.ComposerOffers, c.Dispatches,
			o4PercentileMS(offerLatMS, 50), o4PercentileMS(offerLatMS, 95), o4PercentileMS(offerLatMS, 99),
			o4PercentileMS(composeLatMS, 50), o4PercentileMS(composeLatMS, 95), o4PercentileMS(composeLatMS, 99))
	})
}
