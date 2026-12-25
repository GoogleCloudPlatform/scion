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
	"net/http/httptest"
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

func draftSeen(msgs []voiceproto.Message) bool {
	for _, m := range msgs {
		if d, ok := m.(voiceproto.DraftUpdateMessage); ok && d.State == voiceproto.DraftStateDraft {
			return true
		}
	}
	return false
}

// TestHubWS_OpenAI_EvidenceWaitBoundedToTurn drives the production Hub wiring
// against the offline OpenAI mock with the final input transcript arriving
// after response.done. Delivery intent comes from the verified words, not the
// punctuation: a clear polite or imperative request is drafted with or without
// a terminal question mark, genuine questions never are, and nothing is
// dispatched without an explicit confirmation.
func TestHubWS_OpenAI_EvidenceWaitBoundedToTurn(t *testing.T) {
	const polite = "Could you ask Build in Atlas to check the build"
	cases := []struct {
		name      string
		route     mockOpenAIRoute
		wantDraft bool
	}{
		{"late_final_polite_no_question_mark", mockOpenAIRoute{inputTranscript: polite, lateFinalDelay: 60 * time.Millisecond}, true},
		{"late_final_polite_with_question_mark", mockOpenAIRoute{inputTranscript: polite + "?", lateFinalDelay: 60 * time.Millisecond}, true},
		{"late_final_imperative_no_question_mark", mockOpenAIRoute{inputTranscript: "Tell Build in Atlas to check the build", lateFinalDelay: 60 * time.Millisecond}, true},
		{"late_final_imperative_with_question_mark", mockOpenAIRoute{inputTranscript: "Tell Build in Atlas to check the build?", lateFinalDelay: 60 * time.Millisecond}, true},
		{"late_final_question_mark_only", mockOpenAIRoute{inputTranscript: "?", lateFinalDelay: 60 * time.Millisecond}, false},
		{"late_final_read_question", mockOpenAIRoute{inputTranscript: "What did Build in Atlas say?", lateFinalDelay: 60 * time.Millisecond}, false},
		{"late_final_pending_question", mockOpenAIRoute{inputTranscript: "Any pending replies?", lateFinalDelay: 60 * time.Millisecond}, false},
		{"wrong_item_final_with_question_mark", mockOpenAIRoute{inputTranscript: polite + "?", lateFinalDelay: 60 * time.Millisecond, lateFinalWrongItem: true}, false},
		{"missing_evidence_with_question_mark", mockOpenAIRoute{inputTranscript: polite + "?", evidenceMode: providertest.EvidenceNever}, false},
		{"final_after_bounded_wait_with_question_mark", mockOpenAIRoute{inputTranscript: polite + "?", lateFinalDelay: openai.DefaultEvidenceWaitTimeout + 500*time.Millisecond}, false},
		{"late_final_status_question", mockOpenAIRoute{inputTranscript: "Did Build in Atlas check the build?", lateFinalDelay: 60 * time.Millisecond}, false},
		{"late_final_status_question_no_question_mark", mockOpenAIRoute{inputTranscript: "Did Build in Atlas check the build", lateFinalDelay: 60 * time.Millisecond}, false},
		{"late_final_pending_summary_misrouted", mockOpenAIRoute{inputTranscript: "Summarize my pending replies", lateFinalDelay: 60 * time.Millisecond}, false},
		{"wrong_item_final", mockOpenAIRoute{inputTranscript: polite, lateFinalDelay: 60 * time.Millisecond, lateFinalWrongItem: true}, false},
		{"missing_evidence", mockOpenAIRoute{evidenceMode: providertest.EvidenceNever}, false},
		{"final_after_bounded_wait", mockOpenAIRoute{inputTranscript: polite, lateFinalDelay: openai.DefaultEvidenceWaitTimeout + 500*time.Millisecond}, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockOpenAIServer(t)
			hub := newIntegratedHubDeps(t)
			aliceID := uuid.NewString()
			_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
			hub.setAllowed(aliceID, agBuild.ID, true)

			pcm := []byte{0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7, byte(i + 1), 0x01, 0x02}
			route := tc.route
			route.targetHint, route.projectHint, route.body = "build", "atlas", "check the build"
			mock.registerPCMRoute(pcm, route)

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeOpenAI
			cfg.OpenAI = OpenAIProviderConfig{
				EndpointURL:             mock.wsURL(),
				Model:                   openai.DefaultModel,
				AllowInsecureLoopbackWS: true,
				CredentialLookup:        func(context.Context) (string, error) { return "test-openai-key", nil },
			}
			srv := httptest.NewServer(NewHandler(hub, cfg))
			defer srv.Close()

			conn, ready := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
			defer func() { _ = conn.Close() }()
			commitAudioTurnWS(t, conn, ready.Epoch, "utt_bounded", 1, pcm)
			msgs := drainWSForBlockedTurn(t, conn, openai.DefaultEvidenceWaitTimeout+1500*time.Millisecond)

			assert.Equal(t, tc.wantDraft, draftSeen(msgs), "draft presence")
			hub.mu.Lock()
			assert.Empty(t, hub.dispatched, "a turn must never dispatch without explicit confirmation")
			hub.mu.Unlock()
		})
	}
}

// TestHubWS_OpenAI_CancelDuringEvidenceWaitSendsNothing closes the client
// while the provider is waiting for the current turn's final transcript.
func TestHubWS_OpenAI_CancelDuringEvidenceWaitSendsNothing(t *testing.T) {
	mock := newMockOpenAIServer(t)
	hub := newIntegratedHubDeps(t)
	aliceID := uuid.NewString()
	_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
	hub.setAllowed(aliceID, agBuild.ID, true)

	pcm := []byte{0xB1, 0xB2, 0xB3, 0xB4, 0xB5, 0xB6, 0xB7, 0xB8, 0x01, 0x02}
	mock.registerPCMRoute(pcm, mockOpenAIRoute{
		targetHint: "build", projectHint: "atlas", body: "check the build",
		inputTranscript: "Could you ask Build in Atlas to check the build",
		lateFinalDelay:  openai.DefaultEvidenceWaitTimeout - 50*time.Millisecond,
	})

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeOpenAI
	cfg.OpenAI = OpenAIProviderConfig{
		EndpointURL:             mock.wsURL(),
		Model:                   openai.DefaultModel,
		AllowInsecureLoopbackWS: true,
		CredentialLookup:        func(context.Context) (string, error) { return "test-openai-key", nil },
	}
	srv := httptest.NewServer(NewHandler(hub, cfg))
	defer srv.Close()

	conn, ready := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
	commitAudioTurnWS(t, conn, ready.Epoch, "utt_cancel", 1, pcm)
	time.Sleep(50 * time.Millisecond)
	_ = conn.Close()

	require.Eventually(t, func() bool { return mock.closedConns.Load() >= 1 }, 5*time.Second, 20*time.Millisecond,
		"provider connection must close after the client cancels")
	hub.mu.Lock()
	defer hub.mu.Unlock()
	assert.Empty(t, hub.dispatched, "cancellation must produce zero sends")
}

// TestHubWS_Gemini_UnverifiedInputNeverDispatches pairs polite requests (with
// and without a question mark) and a status question against the Gemini mock
// with and without verified input transcription. No turn dispatches.
func TestHubWS_Gemini_UnverifiedInputNeverDispatches(t *testing.T) {
	transcripts := []string{
		"Could you ask Build in Atlas to check the build",
		"Could you ask Build in Atlas to check the build?",
		"Did Build in Atlas check the build?",
		"",
	}
	for i, tr := range transcripts {
		for _, mode := range []providertest.EvidenceMode{providertest.EvidenceBeforeTool, providertest.EvidenceNever} {
			name := fmt.Sprintf("case_%d_mode_%v", i, mode)
			t.Run(name, func(t *testing.T) {
				mock := newMockGeminiServer(t)
				hub := newIntegratedHubDeps(t)
				aliceID := uuid.NewString()
				_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
				hub.setAllowed(aliceID, agBuild.ID, true)

				pcm := []byte{0xC1, 0xC2, 0xC3, 0xC4, 0xC5, 0xC6, 0xC7, byte(i + 1), 0x01, 0x02}
				mock.registerPCMRoute(pcm, mockRoute{
					targetHint: "build", projectHint: "atlas", body: "check the build",
					inputTranscript: tr, evidenceMode: mode,
				})
				cfg := DefaultConfig()
				cfg.ProviderMode = ProviderModeGemini
				cfg.Gemini = GeminiProviderConfig{
					EndpointURL:             mock.wsURL(),
					CredentialLookup:        gemini.StaticCredentialLookup("offline-test-key"),
					AllowInsecureLoopbackWS: true,
				}
				srv := httptest.NewServer(NewHandler(hub, cfg))
				defer srv.Close()

				conn, ready := dialVoiceWSWithCaps(t, srv.URL, aliceID, "", []string{voiceproto.CapabilityDraft})
				defer func() { _ = conn.Close() }()
				commitAudioTurnWS(t, conn, ready.Epoch, "utt_gem", 1, pcm)
				_ = drainWSForBlockedTurn(t, conn, 700*time.Millisecond)

				hub.mu.Lock()
				defer hub.mu.Unlock()
				assert.Empty(t, hub.dispatched, "unverified or unconfirmed input must never dispatch")
			})
		}
	}
}
