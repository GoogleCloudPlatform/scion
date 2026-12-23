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
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

// TestFirstProofAndPairedAB_HubGemini exercises the Hub WebSocket voice handler
// end-to-end against a real enttest store, real delegate.Handlers, and the
// offline mock Gemini Live server with both autoTurns=false and autoTurns=true
// (design §6.1, §6.2; ptone/scion#12555).
//
// Note: Gemini input evidence is currently Unavailable on every turn pending
// a voice-mode-designer decision on itemless attribution (so Case A cannot be
// grounded on Gemini until that lands; it dispatches here only because evidence
// is non-enforcing, while Case B stays skipped-to-G3a). ProviderModeOpenAI hub
// wiring lives on unmerged scion/vm-openai-p2; OpenAI paired A/B tests run at
// the adapter loopback + Session layer in pkg/voiceproto/openai/evidence_test.go.
func TestFirstProofAndPairedAB_HubGemini(t *testing.T) {
	for _, autoTurns := range []bool{false, true} {
		label := "autoTurns_false"
		if autoTurns {
			label = "autoTurns_true"
		}

		t.Run("CaseA_ClearBuildInAtlas_"+label, func(t *testing.T) {
			mock := newMockGeminiServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns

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

			sendPCMUtterance(t, conn, ready.Epoch, "u_clear", 1, pcmClear, voiceproto.InputDispositionCommit)
			_, msgs, _ := readUntilGeneratedPlaybackEnd(t, conn, 3*time.Second)

			var tr voiceproto.ToolResultMessage
			found := false
			for _, m := range msgs {
				if tm, ok := m.(voiceproto.ToolResultMessage); ok {
					tr = tm
					found = true
				}
			}
			require.True(t, found, "expected tool.result for clear grounded request")
			assert.Equal(t, voiceproto.ToolOutcomeAccepted, tr.Outcome)
			assert.Equal(t, "build", tr.Recipient)

			hub.mu.Lock()
			assert.Len(t, hub.dispatched, 1, "clear grounded request must produce exactly 1 dispatch")
			assert.Len(t, hub.dispatchSnaps, 1)
			hub.mu.Unlock()

			mock.promptCapture.AssertPromptHygiene(t, "canary-zebra")
		})

		t.Run("CaseB_UnsupportedNoIntent_"+label, func(t *testing.T) {
			mock := newMockGeminiServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns

			aliceID := uuid.NewString()
			_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "atlas", "build")
			_, _, agCanary := seedIntEntity(t, hub.st, aliceID, "canary-proj", "canary-zebra")
			hub.setAllowed(aliceID, agBuild.ID, true)
			hub.setAllowed(aliceID, agCanary.ID, true)

			// Identical ToolCall as Case A, but evidence has no send intent.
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
			_, _, _ = readUntilGeneratedPlaybackEnd(t, conn, 3*time.Second)

			mock.promptCapture.AssertPromptHygiene(t, "canary-zebra")

			// Pre-send enforcement (Session.guardedSend) lands in G3a (ptone/scion#12555).
			// Once G3a lands, replace this skip with:
			//   hub.mu.Lock()
			//   assert.Empty(t, hub.dispatched)
			//   assert.Empty(t, hub.dispatchSnaps)
			//   hub.mu.Unlock()
			t.Skip("G3a: awaiting Session.guardedSend enforcement (ptone/scion#12555); expected hub.dispatched==0 and hub.dispatchSnaps==0")
		})

		t.Run("CaseB_MissingEvidence_"+label, func(t *testing.T) {
			mock := newMockGeminiServer(t)
			hub := newIntegratedHubDeps(t)
			hub.autoTurns = autoTurns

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
			_, _, _ = readUntilGeneratedPlaybackEnd(t, conn, 3*time.Second)

			mock.promptCapture.AssertPromptHygiene(t, "build")
			t.Skip("G3a: awaiting Session.guardedSend enforcement (ptone/scion#12555); expected hub.dispatched==0 when evidence is missing")
		})
	}
}
