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
				SessionID:            "sess-parity-" + tc.name,
				UserID:               userID,
				Clock:                func() time.Time { return now },
				Directory:            dir,
				EnforcePreSendGround: true,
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
	frames, err := w.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	return frames, text, err
}

// TestProactiveTriage_FullLiveLifecycleSettlementThenLaterAndDismiss exercises
// the full live scheduler lifecycle (pending -> ClaimForSpeech -> playback ->
// FlushAcks -> CompleteSpeechAttempt) without pre-seeding a spoken row, then
// verifies:
//  1. "Later" succeeds against the settled revision (DB status -> snoozed),
//  2. "Dismiss that update" succeeds against the settled revision (DB status -> dismissed),
//  3. A concurrent topic resolution arriving before "Later" refuses cleanly and
//     leaves the DB row resolved.
func TestProactiveTriage_FullLiveLifecycleSettlementThenLaterAndDismiss(t *testing.T) {
	ctx := context.Background()

	runLiveLifecycle := func(t *testing.T, topic string) (*parityHarness, *store.VoiceProactiveUpdate, func(uttID, text string) []voiceproto.Message) {
		t.Helper()
		h := newParityHarness(t, "gemini", false, "")

		// Rebuild Session with parityPlanWrapper so PlanUtterance returns the
		// turn transcript while SynthesizeSpeechWithTranscript hits the real
		// Gemini loopback server, wired to the exact same store, leaseCtrl,
		// and ProactiveScheduler.
		wrappedProv := &parityPlanWrapper{Provider: h.mock.provider}
		disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{
			{AgentID: h.agentID, DisplayName: "Build", Project: "Atlas", Allowed: true},
		})
		sess := voiceproto.NewSession(wrappedProv, disp, voiceproto.SessionConfig{
			SessionID: "sess-live-" + topic,
			UserID:    h.ownerID,
			Clock:     h.clock,
			Directory: []voiceproto.DirectoryAgent{
				{AgentID: h.agentID, DisplayName: "Build", Project: "Atlas", Allowed: true},
			},
			EnforcePreSendGround: true,
		})
		sess.SetExtSubprotocol(true)
		sess.SetProactiveAllowed(true)
		_, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
			V:              voiceproto.ProtocolVersion,
			Type:           voiceproto.TypeSessionHello,
			ClientKind:     voiceproto.ClientKindWeb,
			Capabilities:   []string{voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityDraft},
			Audio:          voiceproto.DefaultAudioFormat(),
			DeviceID:       h.deviceID,
			InstallationID: h.installationID,
			Visible:        true,
			AudioReady:     true,
		})
		require.NoError(t, err)
		_, _ = sess.DrainOutbound()
		h.rec.Session = sess
		h.sched = NewProactiveScheduler(ProactiveSchedulerConfig{
			Store:          h.ps,
			LeaseCtrl:      h.leaseCtrl,
			SessionRec:     h.rec,
			UserID:         h.ownerID,
			InstallationID: h.installationID,
			Enabled:        func() bool { return true },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{
					Allowed:         true,
					SenderAgentSlug: u.SenderAgentSlug,
					ProjectSlug:     u.ProjectSlug,
				}, nil
			},
			Clock: h.clock,
		})
		sess.SetProactiveTriager(NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:  h.ps,
			Deps:   newFakeDeps(),
			UserID: h.ownerID,
			Snapshot: func() AuthSnapshot {
				return h.rec.CurrentAuthSnapshot()
			},
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{
					Allowed:         true,
					SenderAgentSlug: u.SenderAgentSlug,
					ProjectSlug:     u.ProjectSlug,
				}, nil
			},
			Clock: h.clock,
		}))

		upd := h.seedUpdateWithTopic(topic, "The release is blocked on a failing test.", h.clock())
		// Wait past 1.5s quiet gate so scheduler claims and speaks.
		h.advance(2 * time.Second)
		require.True(t, h.sched.EvaluateAndSpeak(ctx), "expected scheduler to claim and start playback")

		// Drain outbound frames to get playback_id/generation/final frame seq and send completed ack.
		msgs, allFrames := sess.DrainOutbound()
		var pbStart *voiceproto.PlaybackStartMessage
		for _, m := range msgs {
			// Skip the nonverbal arrival cue stream that precedes the speech.
			if p, ok := m.(voiceproto.PlaybackStartMessage); ok && p.Kind != voiceproto.PlaybackKindCue {
				cp := p
				pbStart = &cp
			}
		}
		require.NotNil(t, pbStart, "expected playback.start for proactive update")
		var frames []voiceproto.AudioFrame
		for _, f := range allFrames {
			if f.Flags&voiceproto.FrameFlagCue == 0 {
				frames = append(frames, f)
			}
		}
		lastSeq := pbStart.StartSeq + int64(len(frames)) - 1
		if lastSeq < pbStart.StartSeq {
			lastSeq = pbStart.StartSeq
		}

		require.NoError(t, sess.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypePlaybackAck,
			Epoch:      sess.Epoch(),
			PlaybackID: pbStart.PlaybackID,
			Generation: pbStart.Generation,
			Seq:        lastSeq,
			Status:     voiceproto.PlaybackAckCompleted,
		}))
		// FlushAcks runs CompleteSpeechAttempt (bumping Revision from R+1 to R+2)
		// and propagates R+2 onto Session's activeUpdateRef.
		h.sched.FlushAcks(ctx)

		settled, err := h.ps.GetUpdate(ctx, h.ownerID, upd.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusSpoken, settled.DeliveryStatus)
		require.Equal(t, upd.Revision+2, settled.Revision)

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
			out, _ := sess.DrainOutbound()
			return out
		}
		return h, settled, runTurn
	}

	t.Run("later after live settlement transitions DB to snoozed", func(t *testing.T) {
		h, settled, runTurn := runLiveLifecycle(t, "release-later")
		msgs := runTurn("utt-later", "Later")
		got, err := h.ps.GetUpdate(ctx, h.ownerID, settled.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusSnoozed, got.DeliveryStatus)
		var sawAck bool
		for _, m := range msgs {
			if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && strings.Contains(c.Text, "Deferred Build's update.") {
				sawAck = true
			}
		}
		require.True(t, sawAck, "expected Deferred ack after live settlement")
	})

	t.Run("dismiss after live settlement transitions DB to dismissed", func(t *testing.T) {
		h, settled, runTurn := runLiveLifecycle(t, "release-dismiss")
		msgs := runTurn("utt-dismiss", "Dismiss that update")
		got, err := h.ps.GetUpdate(ctx, h.ownerID, settled.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusDismissed, got.DeliveryStatus)
		var sawAck bool
		for _, m := range msgs {
			if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && strings.Contains(c.Text, "Dismissed.") {
				sawAck = true
			}
		}
		require.True(t, sawAck, "expected Dismissed ack after live settlement")
	})

	t.Run("concurrent topic resolution before Later refuses cleanly", func(t *testing.T) {
		h, settled, runTurn := runLiveLifecycle(t, "release-resolved")
		// Simulate topic resolving concurrently before the user says "Later".
		resolvedRow := *settled
		resolvedRow.TopicState = store.VoiceProactiveTopicResolved
		resolvedRow.DeliveryStatus = store.VoiceProactiveStatusResolved
		_, err := h.ps.UpdateItemCAS(ctx, &resolvedRow, settled.Revision)
		require.NoError(t, err)

		msgs := runTurn("utt-later-stale", "Later")
		got, err := h.ps.GetUpdate(ctx, h.ownerID, settled.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusResolved, got.DeliveryStatus)
		var sawConflict bool
		for _, m := range msgs {
			if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && strings.Contains(c.Text, "already changed") {
				sawConflict = true
			}
		}
		require.True(t, sawConflict, "expected revision conflict notice when topic resolved concurrently")
	})
}

// TestHubProactiveTriager_CountUnreadUpdates_SQLiteBadgeParity verifies against
// a real SQLite ProactiveStore that HubProactiveTriager.CountUnreadUpdates
// produces the exact same authorized unread count as GET /api/v1/voice/updates
// (unread_pending_count badge), including two same-sender cards counting twice
// and excluding seen, snoozed, spoken, expired, dismissed, resolved, and
// revoked items.
func TestHubProactiveTriager_CountUnreadUpdates_SQLiteBadgeParity(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	t.Cleanup(func() { _ = client.Close() })
	ps := entadapter.NewVoiceProactiveStore(client)

	userID := uuid.NewString()
	projID := uuid.NewString()
	agentA := uuid.NewString()
	agentB := uuid.NewString()
	agentRevoked := uuid.NewString()
	convID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	seenAt := now.Add(-2 * time.Minute)
	snoozeUntil := now.Add(time.Hour)

	seed := func(senderID, slug, topic, status string, mutate func(u *store.VoiceProactiveUpdate)) *store.VoiceProactiveUpdate {
		t.Helper()
		msgID := uuid.NewString()
		u := &store.VoiceProactiveUpdate{
			ID:                   uuid.NewString(),
			OwnerUserID:          userID,
			SourceKey:            "message:" + msgID,
			SourceMessageID:      msgID,
			SourceConversationID: convID,
			ProjectID:            projID,
			SenderAgentID:        senderID,
			SenderAgentSlug:      slug,
			ProjectSlug:          "Atlas",
			Category:             store.VoiceProactiveCategoryBlocker,
			Topic:                topic,
			TopicRevision:        1,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              "Synthetic update " + topic,
			DeliveryStatus:       status,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            now,
			UpdatedAt:            now,
			ExpiresAt:            now.Add(24 * time.Hour),
		}
		if mutate != nil {
			mutate(u)
		}
		created, err := ps.CreateUpdate(ctx, u)
		require.NoError(t, err)
		return created
	}

	// 3 authorized unread items: 2 from same sender BuildB + 1 from BuildA.
	seed(agentB, "BuildB", "b-1", store.VoiceProactiveStatusCatchUp, nil)
	seed(agentB, "BuildB", "b-2", store.VoiceProactiveStatusCardOnly, nil)
	seed(agentA, "BuildA", "a-1", store.VoiceProactiveStatusPending, nil)

	// Excluded items: seen (persisted via UpdateItemCAS just like mark_seen),
	// snoozed, spoken, expired, dismissed, resolved, revoked.
	seenRow := seed(agentA, "BuildA", "seen-1", store.VoiceProactiveStatusPending, nil)
	seenRow.SeenAt = &seenAt
	_, err := ps.UpdateItemCAS(ctx, seenRow, seenRow.Revision)
	require.NoError(t, err)
	seed(agentA, "BuildA", "snoozed-1", store.VoiceProactiveStatusSnoozed, func(u *store.VoiceProactiveUpdate) { u.SnoozeUntil = &snoozeUntil })
	seed(agentA, "BuildA", "spoken-1", store.VoiceProactiveStatusSpoken, nil)
	seed(agentA, "BuildA", "expired-1", store.VoiceProactiveStatusPending, func(u *store.VoiceProactiveUpdate) { u.ExpiresAt = now.Add(-time.Minute) })
	seed(agentA, "BuildA", "dismissed-1", store.VoiceProactiveStatusDismissed, nil)
	seed(agentA, "BuildA", "resolved-1", store.VoiceProactiveStatusResolved, func(u *store.VoiceProactiveUpdate) { u.TopicState = store.VoiceProactiveTopicResolved })
	seed(agentRevoked, "Revoked", "revoked-1", store.VoiceProactiveStatusPending, nil)

	verifyAccess := func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
		if u.SenderAgentID == agentRevoked {
			return SourceAccessResult{Allowed: false}, nil
		}
		return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
	}

	triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
		Store:        ps,
		UserID:       userID,
		Snapshot:     func() AuthSnapshot { return AuthSnapshot{UserID: userID} },
		VerifyAccess: verifyAccess,
		Clock:        func() time.Time { return now },
	})

	count, complete, err := triager.CountUnreadUpdates(ctx)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, 3, count)

	// Confirm exact parity with GET /api/v1/voice/updates unread_pending_count.
	httpDeps := &badgeParityTestDeps{
		store:        ps,
		userID:       userID,
		verifyAccess: verifyAccess,
	}
	handler := NewProactiveHTTPHandler(httpDeps)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/updates?limit=50", nil)
	rec := httptest.NewRecorder()
	handler.HandleListUpdates(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp listProactiveUpdatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, resp.UnreadPendingCount, count, "CountUnreadUpdates must match GET /api/v1/voice/updates unread_pending_count badge")
}

type badgeParityTestDeps struct {
	ProactiveDeps
	store        ProactiveStore
	userID       string
	verifyAccess func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
}

func (d *badgeParityTestDeps) ExperimentEnabled() bool { return true }
func (d *badgeParityTestDeps) AdmitUserRequest(_ *http.Request) AdmitResult {
	return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: d.userID}}
}
func (d *badgeParityTestDeps) Store() ProactiveStore { return d.store }
func (d *badgeParityTestDeps) VerifyUpdateSourceAccess(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
	return d.verifyAccess(ctx, snap, u)
}
