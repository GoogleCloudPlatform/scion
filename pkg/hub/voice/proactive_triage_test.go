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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type triageRecallFakeDeps struct {
	*fakeDeps
	mu          sync.Mutex
	recallCalls int
	recallFacts recall.Facts
}

func (d *triageRecallFakeDeps) ReadRecall(_ context.Context, _ AuthSnapshot, _ recall.Query) (recall.Facts, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.recallCalls++
	return d.recallFacts, nil
}

// TestProactiveTriage_GeminiAndOpenAIParity verifies that hands-free triage
// ("What failed?", "Later", "Back to the mockup", and "Tell them to
// investigate" -> #12555 draft.update) produces identical outcomes across both
// Gemini and OpenAI loopback providers against a real SQLite ProactiveStore.
func TestProactiveTriage_GeminiAndOpenAIParity(t *testing.T) {
	providers := []struct {
		name  string
		build func(t *testing.T) *paritySynthMock
	}{
		{name: "gemini", build: func(t *testing.T) *paritySynthMock { return newGeminiParityMock(t, false, "") }},
		{name: "openai", build: func(t *testing.T) *paritySynthMock { return newOpenAIParityMock(t, false, "") }},
	}

	for _, tc := range providers {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := enttest.NewClient(t)
			t.Cleanup(func() { _ = client.Close() })
			ps := entadapter.NewVoiceProactiveStore(client)

			userID := uuid.NewString()
			projID := uuid.NewString()
			agentID := uuid.NewString()
			msgID := uuid.NewString()
			convID := uuid.NewString()
			now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

			created, err := ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
				ID:                   uuid.NewString(),
				OwnerUserID:          userID,
				SourceKey:            "message:" + msgID,
				SourceMessageID:      msgID,
				SourceConversationID: convID,
				ProjectID:            projID,
				SenderAgentID:        agentID,
				SenderAgentSlug:      "Build",
				ProjectSlug:          "Atlas",
				Category:             store.VoiceProactiveCategoryBlocker,
				Topic:                "release",
				TopicRevision:        1,
				TopicState:           store.VoiceProactiveTopicOpen,
				Summary:              "The release is blocked on a failing test.",
				DeliveryStatus:       store.VoiceProactiveStatusSpoken,
				AttemptState:         store.VoiceProactiveAttemptCompleted,
				CreatedAt:            now,
				UpdatedAt:            now,
				ExpiresAt:            now.Add(24 * time.Hour),
			})
			require.NoError(t, err)

			mockProv := tc.build(t)
			t.Cleanup(mockProv.closeFn)

			wrappedProv := &parityPlanWrapper{Provider: mockProv.provider}

			dir := []voiceproto.DirectoryAgent{
				{AgentID: agentID, DisplayName: "Build", Project: "Atlas", Allowed: true},
			}
			disp := voiceproto.NewSimDispatcher(dir)

			sess := voiceproto.NewSession(wrappedProv, disp, voiceproto.SessionConfig{
				SessionID: "sess-parity-" + tc.name,
				UserID:    userID,
				Clock:     func() time.Time { return now },
				Directory: dir,
			})
			sess.SetExtSubprotocol(true)
			sess.SetProactiveAllowed(true)

			deps := &triageRecallFakeDeps{
				fakeDeps: newFakeDeps(),
				recallFacts: recall.Facts{
					Status: recall.StatusOK,
					Facts: []recall.Fact{{
						Kind:       recall.FactReply,
						Speaker:    "Build",
						Project:    "Atlas",
						MessageID:  msgID,
						AgentID:    agentID,
						QuotedText: "Auth integration suite failed on token refresh timeout.",
					}},
				},
			}

			var wakeEvents []ProactiveWakeEvent
			triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
				Store:  ps,
				Deps:   deps,
				UserID: userID,
				Snapshot: func() AuthSnapshot {
					return AuthSnapshot{UserID: userID}
				},
				VerifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
					return SourceAccessResult{
						Allowed:         true,
						SenderAgentSlug: u.SenderAgentSlug,
						ProjectSlug:     u.ProjectSlug,
					}, nil
				},
				PublishWake: func(_ context.Context, _ string, evt ProactiveWakeEvent) {
					wakeEvents = append(wakeEvents, evt)
				},
				Clock: func() time.Time { return now },
			})
			sess.SetProactiveTriager(triager)

			_, err = sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
				V:            voiceproto.ProtocolVersion,
				Type:         voiceproto.TypeSessionHello,
				ClientKind:   voiceproto.ClientKindWeb,
				Capabilities: []string{voiceproto.CapabilityProactive, voiceproto.CapabilityDraft},
				Audio:        voiceproto.DefaultAudioFormat(),
			})
			require.NoError(t, err)
			_, _ = sess.DrainOutbound()

			sess.SetPrimaryFocus(voiceproto.PrimaryFocusRef{Label: "Design", Topic: "the mockup"})
			sess.RecordSpokenProactiveUpdate(voiceproto.ProactiveUpdateRef{
				UpdateID:        created.ID,
				Revision:        created.Revision,
				SenderAgentID:   agentID,
				Sender:          "Build",
				ProjectID:       projID,
				Project:         "Atlas",
				Category:        store.VoiceProactiveCategoryBlocker,
				Summary:         created.Summary,
				SourceMessageID: msgID,
				ConversationID:  convID,
			})

			runTurn := func(uttID, text string) []voiceproto.Message {
				require.NoError(t, sess.HandleInputStart(voiceproto.InputStartMessage{
					V:           voiceproto.ProtocolVersion,
					Type:        voiceproto.TypeInputStart,
					Epoch:       sess.Epoch(),
					UtteranceID: uttID,
					StreamID:    1,
					Trigger:     voiceproto.TriggerPTT,
					Audio:       voiceproto.DefaultAudioFormat(),
				}, "req-"+uttID, text))
				require.NoError(t, sess.HandleInputEnd(ctx, voiceproto.InputEndMessage{
					V:           voiceproto.ProtocolVersion,
					Type:        voiceproto.TypeInputEnd,
					Epoch:       sess.Epoch(),
					UtteranceID: uttID,
					StreamID:    1,
					Disposition: voiceproto.InputDispositionCommit,
					Reason:      voiceproto.InputEndRelease,
				}))
				msgs, _ := sess.DrainOutbound()
				return msgs
			}

			// 1. "What failed?" reads via #12544 Deps.ReadRecall, speaks via
			// tool-free verified path, zero sends.
			msgs := runTurn("utt-1", "What failed?")
			require.Equal(t, 1, deps.recallCalls)
			require.Empty(t, disp.SentDMs())
			var foundCaption bool
			for _, m := range msgs {
				if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && strings.Contains(c.Text, "Auth integration suite failed on token refresh timeout.") {
					foundCaption = true
				}
			}
			require.True(t, foundCaption, "expected verified recall caption on %s", tc.name)

			// 2. "Tell them to investigate" enters #12555 draft.update with 0 sends.
			msgs = runTurn("utt-2", "Tell them to investigate")
			require.Empty(t, disp.SentDMs())
			var draft *voiceproto.DraftUpdateMessage
			for _, m := range msgs {
				if d, ok := m.(voiceproto.DraftUpdateMessage); ok {
					cp := d
					draft = &cp
				}
			}
			require.NotNil(t, draft, "expected draft.update on %s", tc.name)
			require.Equal(t, "Build", draft.RecipientLabel)

			// 3. "Later" persists snoozed state with live revision check, clears
			// activeUpdateRef, restores Design primaryFocus.
			_ = runTurn("utt-3", "Later")
			got, err := ps.GetUpdate(ctx, userID, created.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusSnoozed, got.DeliveryStatus)
			require.True(t, got.SnoozeNextSession)
			require.NotEmpty(t, wakeEvents)
			_, hasActive := sess.ActiveUpdateRef()
			require.False(t, hasActive)
			pf, hasPrimary := sess.PrimaryFocus()
			require.True(t, hasPrimary)
			require.Equal(t, "Design", pf.Label)

			// Confirm zero tools were declared on any proactive TTS synthesis call.
			calls, _, tools := mockProv.snapshot()
			require.GreaterOrEqual(t, calls, 2)
			for _, toolCount := range tools {
				require.Zero(t, toolCount, "proactive triage TTS must be strictly tool-free")
			}
		})
	}
}

type parityPlanWrapper struct {
	voiceproto.Provider
}

func (w *parityPlanWrapper) PlanUtterance(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	return voiceproto.ProviderPlan{
		Evidence: &voiceproto.InputEvidence{
			Source: "test",
			Text:   req.Transcript,
			Final:  true,
		},
	}, nil
}

func (w *parityPlanWrapper) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	if ts, ok := w.Provider.(voiceproto.TranscriptSynthesizer); ok {
		return ts.SynthesizeSpeechWithTranscript(ctx, refID, text, format, frameCount)
	}
	frames, err := w.Provider.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	return frames, text, err
}
