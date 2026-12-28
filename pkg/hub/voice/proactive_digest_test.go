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
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestProactiveDigest_DeduplicateAndLiveRecheck(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	projAtlas := uuid.NewString()
	projOrion := uuid.NewString()
	agentBuild := uuid.NewString()
	agentDesign := uuid.NewString()
	agentQA := uuid.NewString()
	agentMuted := uuid.NewString()

	revokedID := uuid.NewString()
	resolvedDecID := uuid.NewString()
	pendingDecID := uuid.NewString()
	latestTopicID := uuid.NewString()
	standalone1ID := uuid.NewString()
	standalone2ID := uuid.NewString()

	dismissedAt := now.Add(-5 * time.Minute)

	// 10 notices across 2 projects:
	// - 2 superseded/older revisions of ("Atlas", Build, "release-check") -> collapsed to latestTopicID
	// - 1 resolved topic row -> excluded
	// - 1 dismissed row -> excluded
	// - 1 expired row -> excluded
	// - 1 muted sender row -> excluded
	// - 1 access-revoked row -> excluded by live recheck
	// - 1 resolved decision -> excluded by live recheck
	// - 1 pending decision (Design, Atlas) -> KEPT
	// - 2 standalone open catch_up items (QA in Orion, Build in Atlas) -> KEPT
	// Total current authorized items = 4 across 2 projects.
	rows := []*store.VoiceProactiveUpdate{
		// Older topic rev 1 (even if status still pending in a race, topic dedupe keeps rev 2 only)
		{
			ID: uuid.NewString(), ProjectID: projAtlas, SenderAgentID: agentBuild,
			SenderAgentSlug: "Build", ProjectSlug: "Atlas", Category: store.VoiceProactiveCategoryBlocker,
			Topic: "release-check", TopicRevision: 1, TopicState: store.VoiceProactiveTopicOpen,
			Summary: "Old release blocker rev 1", DeliveryStatus: store.VoiceProactiveStatusCatchUp,
			CursorSeq: 1, CreatedAt: now.Add(-10 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Latest topic rev 2 -> KEPT (#1)
		{
			ID: latestTopicID, ProjectID: projAtlas, SenderAgentID: agentBuild,
			SenderAgentSlug: "Build", ProjectSlug: "Atlas", Category: store.VoiceProactiveCategoryBlocker,
			Topic: "release-check", TopicRevision: 2, TopicState: store.VoiceProactiveTopicOpen,
			Summary: "Updated release blocker rev 2", DeliveryStatus: store.VoiceProactiveStatusCatchUp,
			CursorSeq: 2, CreatedAt: now.Add(-8 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Superseded topic row -> excluded
		{
			ID: uuid.NewString(), ProjectID: projAtlas, SenderAgentID: agentBuild,
			SenderAgentSlug: "Build", ProjectSlug: "Atlas", Category: store.VoiceProactiveCategoryBlocker,
			Topic: "old-topic", TopicRevision: 1, TopicState: store.VoiceProactiveTopicSuperseded,
			Summary: "Superseded", DeliveryStatus: store.VoiceProactiveStatusSuperseded,
			CursorSeq: 3, CreatedAt: now.Add(-7 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Resolved topic row -> excluded
		{
			ID: uuid.NewString(), ProjectID: projAtlas, SenderAgentID: agentBuild,
			SenderAgentSlug: "Build", ProjectSlug: "Atlas", Category: store.VoiceProactiveCategoryCompletion,
			Topic: "done-topic", TopicRevision: 1, TopicState: store.VoiceProactiveTopicResolved,
			Summary: "Resolved", DeliveryStatus: store.VoiceProactiveStatusResolved,
			CursorSeq: 4, CreatedAt: now.Add(-6 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Dismissed row -> excluded
		{
			ID: uuid.NewString(), ProjectID: projOrion, SenderAgentID: agentQA,
			SenderAgentSlug: "QA", ProjectSlug: "Orion", Category: store.VoiceProactiveCategoryCompletion,
			TopicState: store.VoiceProactiveTopicOpen, DeliveryStatus: store.VoiceProactiveStatusCatchUp,
			DismissedAt: &dismissedAt, Summary: "Dismissed",
			CursorSeq: 5, CreatedAt: now.Add(-6 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Expired row -> excluded
		{
			ID: uuid.NewString(), ProjectID: projOrion, SenderAgentID: agentQA,
			SenderAgentSlug: "QA", ProjectSlug: "Orion", Category: store.VoiceProactiveCategoryCompletion,
			TopicState: store.VoiceProactiveTopicOpen, DeliveryStatus: store.VoiceProactiveStatusCatchUp,
			Summary: "Expired", CursorSeq: 6, CreatedAt: now.Add(-20 * time.Minute), ExpiresAt: now.Add(-time.Minute),
		},
		// Muted agent row -> excluded
		{
			ID: uuid.NewString(), ProjectID: projOrion, SenderAgentID: agentMuted,
			SenderAgentSlug: "Noisy", ProjectSlug: "Orion", Category: store.VoiceProactiveCategoryCompletion,
			TopicState: store.VoiceProactiveTopicOpen, DeliveryStatus: store.VoiceProactiveStatusCatchUp,
			Summary: "Muted sender", CursorSeq: 7, CreatedAt: now.Add(-5 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Access-revoked row -> excluded by live recheck
		{
			ID: revokedID, ProjectID: projOrion, SenderAgentID: agentQA,
			SenderAgentSlug: "QA", ProjectSlug: "Orion", Category: store.VoiceProactiveCategoryBlocker,
			TopicState: store.VoiceProactiveTopicOpen, DeliveryStatus: store.VoiceProactiveStatusCatchUp,
			Summary: "Revoked access", CursorSeq: 8, CreatedAt: now.Add(-5 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Resolved decision -> excluded by live recheck
		{
			ID: resolvedDecID, ProjectID: projAtlas, SenderAgentID: agentDesign,
			SenderAgentSlug: "Design", ProjectSlug: "Atlas", Category: store.VoiceProactiveCategoryDecision,
			DecisionID: uuid.NewString(), TopicState: store.VoiceProactiveTopicOpen,
			DeliveryStatus: store.VoiceProactiveStatusCatchUp, Summary: "Already answered decision",
			CursorSeq: 9, CreatedAt: now.Add(-4 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Pending decision -> KEPT (#2)
		{
			ID: pendingDecID, ProjectID: projAtlas, SenderAgentID: agentDesign,
			SenderAgentSlug: "Design", ProjectSlug: "Atlas", Category: store.VoiceProactiveCategoryDecision,
			DecisionID: uuid.NewString(), TopicState: store.VoiceProactiveTopicOpen,
			DeliveryStatus: store.VoiceProactiveStatusCatchUp, Summary: "Approve typography scale?",
			CursorSeq: 10, CreatedAt: now.Add(-3 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Standalone Orion QA item -> KEPT (#3)
		{
			ID: standalone1ID, ProjectID: projOrion, SenderAgentID: agentQA,
			SenderAgentSlug: "QA", ProjectSlug: "Orion", Category: store.VoiceProactiveCategoryBlocker,
			TopicState: store.VoiceProactiveTopicOpen, DeliveryStatus: store.VoiceProactiveStatusCatchUp,
			Summary:   "Canary failed on checkout.",
			CursorSeq: 11, CreatedAt: now.Add(-3 * time.Minute), ExpiresAt: now.Add(time.Hour),
		},
		// Standalone Atlas Build item -> KEPT (#4)
		{
			ID: standalone2ID, ProjectID: projAtlas, SenderAgentID: agentBuild,
			SenderAgentSlug: "Build", ProjectSlug: "Atlas", Category: store.VoiceProactiveCategoryCompletion,
			TopicState: store.VoiceProactiveTopicOpen, DeliveryStatus: store.VoiceProactiveStatusPending,
			Summary:   "Unit suite passed.",
			CursorSeq: 12, CreatedAt: now.Add(-30 * time.Second), ExpiresAt: now.Add(time.Hour),
		},
	}

	prefs := &store.VoiceProactivePreferences{
		Enabled:           true,
		DeliveryMode:      store.VoiceProactiveDeliverySpoken,
		ProjectScope:      store.VoiceProactiveProjectScopeAll,
		AgentScope:        store.VoiceProactiveAgentScopeAllInProjects,
		MutedAgentIDs:     []string{agentMuted},
		AllowedCategories: store.DefaultVoiceProactiveCategories(),
	}

	verify := func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
		if u.ID == revokedID {
			return SourceAccessResult{Allowed: false}, nil
		}
		if u.ID == resolvedDecID {
			return SourceAccessResult{Allowed: true, DecisionStatus: "approved"}, nil
		}
		if u.ID == pendingDecID {
			return SourceAccessResult{Allowed: true, DecisionStatus: "pending"}, nil
		}
		return SourceAccessResult{Allowed: true}, nil
	}

	plan := BuildDigestPlan(ctx, rows, prefs, AuthSnapshot{UserID: "u1"}, now, DefaultProactiveCatchUpWindow, verify)
	require.True(t, plan.Eligible())
	require.Equal(t, 4, len(plan.Items))
	require.Equal(t, 2, plan.ProjectCount)
	require.True(t, plan.HasCatchUp)

	gotIDs := []string{
		plan.Items[0].Update.ID,
		plan.Items[1].Update.ID,
		plan.Items[2].Update.ID,
		plan.Items[3].Update.ID,
	}
	require.Equal(t, []string{latestTopicID, pendingDecID, standalone1ID, standalone2ID}, gotIDs)
}

func TestProactiveDigest_GeminiOpenAIParity(t *testing.T) {
	for _, providerName := range []string{"gemini", "openai"} {
		t.Run(providerName, func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, providerName, false, "")
			metrics := NewProactiveMetrics()
			h.sched.metrics = metrics

			projAtlas := uuid.NewString()
			projOrion := uuid.NewString()
			agentBuild := uuid.NewString()
			agentDesign := uuid.NewString()
			agentQA := uuid.NewString()

			// Seed 10 notices across 2 projects including superseded revisions and a decision:
			// - 3 revisions of topic "release-gate" (only rev 3 is open; rev 1 & 2 superseded)
			// - 1 resolved topic "lint-fix"
			// - 1 pending decision in Atlas (Design)
			// - 2 standalone catch_up items in Orion (QA)
			// - 3 standalone items in Atlas (Build): 1 dismissed, 2 open
			// => 5 current authorized items across 2 projects!
			seed := func(projID, projSlug, agentID, agentSlug, cat, topic string, topicRev int64, topicState, status, summary string, age time.Duration) *store.VoiceProactiveUpdate {
				u := &store.VoiceProactiveUpdate{
					OwnerUserID:          h.ownerID,
					SourceKey:            "message:" + uuid.NewString(),
					SourceMessageID:      uuid.NewString(),
					SourceConversationID: uuid.NewString(),
					ProjectID:            projID,
					SenderAgentID:        agentID,
					SenderAgentSlug:      agentSlug,
					ProjectSlug:          projSlug,
					Category:             cat,
					Topic:                topic,
					TopicRevision:        topicRev,
					TopicState:           topicState,
					Summary:              summary,
					DeliveryStatus:       status,
					AttemptState:         store.VoiceProactiveAttemptNone,
					CreatedAt:            h.clock().Add(-age),
					ExpiresAt:            h.clock().Add(24 * time.Hour),
				}
				if cat == store.VoiceProactiveCategoryDecision {
					u.DecisionID = uuid.NewString()
				}
				created, err := h.ps.CreateUpdate(ctx, u)
				require.NoError(t, err)
				return created
			}

			// 1-3: topic revisions (1 & 2 superseded, 3 open -> 1 current)
			seed(projAtlas, "Atlas", agentBuild, "Build", store.VoiceProactiveCategoryBlocker, "release-gate", 1, store.VoiceProactiveTopicSuperseded, store.VoiceProactiveStatusSuperseded, "Old blocker rev 1", 8*time.Minute)
			seed(projAtlas, "Atlas", agentBuild, "Build", store.VoiceProactiveCategoryBlocker, "release-gate", 2, store.VoiceProactiveTopicSuperseded, store.VoiceProactiveStatusSuperseded, "Old blocker rev 2", 6*time.Minute)
			seed(projAtlas, "Atlas", agentBuild, "Build", store.VoiceProactiveCategoryBlocker, "release-gate", 3, store.VoiceProactiveTopicOpen, store.VoiceProactiveStatusCatchUp, "Release gate blocked on flaky checkout test.", 5*time.Minute)

			// 4: resolved topic -> excluded
			seed(projAtlas, "Atlas", agentBuild, "Build", store.VoiceProactiveCategoryCompletion, "lint-fix", 1, store.VoiceProactiveTopicResolved, store.VoiceProactiveStatusResolved, "Lint fixed.", 7*time.Minute)

			// 5: pending decision -> current (#2)
			seed(projAtlas, "Atlas", agentDesign, "Design", store.VoiceProactiveCategoryDecision, "", 1, store.VoiceProactiveTopicOpen, store.VoiceProactiveStatusCatchUp, "Approve the updated typography scale?", 4*time.Minute)

			// 6-7: Orion QA -> current (#3, #4)
			seed(projOrion, "Orion", agentQA, "QA", store.VoiceProactiveCategoryBlocker, "", 1, store.VoiceProactiveTopicOpen, store.VoiceProactiveStatusCatchUp, "Staging smoke test timed out.", 4*time.Minute)
			seed(projOrion, "Orion", agentQA, "QA", store.VoiceProactiveCategoryCompletion, "", 1, store.VoiceProactiveTopicOpen, store.VoiceProactiveStatusCatchUp, "Mobile viewport check passed.", 3*time.Minute)

			// 8: dismissed -> excluded
			dRow := seed(projAtlas, "Atlas", agentBuild, "Build", store.VoiceProactiveCategoryCompletion, "", 1, store.VoiceProactiveTopicOpen, store.VoiceProactiveStatusPending, "Dismissed notice.", 3*time.Minute)
			dismissedNext, err := ApplyProactiveUpdateAction(dRow, "dismiss", "", h.clock())
			require.NoError(t, err)
			_, err = h.ps.UpdateItemCAS(ctx, dismissedNext, dRow.Revision)
			require.NoError(t, err)

			// 9-10: 1 open pending item -> current (#5) + 1 already-spoken item -> excluded
			seed(projAtlas, "Atlas", agentBuild, "Build", store.VoiceProactiveCategoryCompletion, "", 1, store.VoiceProactiveTopicOpen, store.VoiceProactiveStatusPending, "Artifact build uploaded.", 20*time.Second)
			seed(projOrion, "Orion", agentQA, "QA", store.VoiceProactiveCategoryCompletion, "", 1, store.VoiceProactiveTopicOpen, store.VoiceProactiveStatusSpoken, "Already spoken notice.", 5*time.Minute)

			h.advance(2 * time.Second)
			require.True(t, h.sched.EvaluateAndSpeak(ctx))

			// Verify provider parity: 1 tool-free synthesis call with exact offer prompt.
			calls, prompts, tools := h.mock.snapshot()
			require.Equal(t, 1, calls)
			require.Equal(t, []int{0}, tools, "digest offer must declare 0 tools")
			require.Len(t, prompts, 1)
			require.Equal(t, "You have 5 updates from 2 projects. Want the highlights?", prompts[0])

			// Verify proactive.digest control frame + playback.start (proactive_digest) + audio frames.
			items := h.rec.Session.DrainOutboundOrdered()
			var digestFrames []voiceproto.ProactiveDigestMessage
			var startKinds []voiceproto.PlaybackKind
			var playbackID string
			var playbackGen uint64
			var lastSentSeq int64
			for _, it := range items {
				switch m := it.Message.(type) {
				case voiceproto.ProactiveDigestMessage:
					digestFrames = append(digestFrames, m)
				case voiceproto.PlaybackStartMessage:
					startKinds = append(startKinds, m.Kind)
					playbackID = m.PlaybackID
					playbackGen = m.Generation
				case voiceproto.PlaybackEndMessage:
					lastSentSeq = m.LastSentSeq
				}
			}
			require.Len(t, digestFrames, 1)
			require.Equal(t, 5, digestFrames[0].UpdateCount)
			require.Equal(t, 2, digestFrames[0].ProjectCount)
			require.Len(t, digestFrames[0].UpdateIDs, 5)
			require.Equal(t, "You have 5 updates from 2 projects. Want the highlights?", digestFrames[0].Prompt)
			require.Equal(t, []voiceproto.PlaybackKind{voiceproto.PlaybackKindCue, voiceproto.PlaybackKindProactiveDigest}, startKinds, "one arrival cue, then the digest offer")

			// Verify atomic DB records: 1 digest_offer rate event (null update_id) + 1 proactive_digest attempt.
			rateEvents, err := h.client.VoiceProactiveRateEvent.Query().
				Where(voiceproactiverateevent.KindEQ(voiceproactiverateevent.KindDigestOffer)).
				All(ctx)
			require.NoError(t, err)
			require.Len(t, rateEvents, 1)
			require.Nil(t, rateEvents[0].UpdateID)

			attempts, err := h.client.VoicePlaybackAttempt.Query().
				Where(voiceplaybackattempt.ItemKindEQ(voiceplaybackattempt.ItemKindProactiveDigest)).
				All(ctx)
			require.NoError(t, err)
			require.Len(t, attempts, 1)
			require.Equal(t, voiceplaybackattempt.StateStarted, attempts[0].State)

			// Settle playback completion via PlaybackAck -> attempt becomes completed.
			require.NotEmpty(t, playbackID)
			require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
				V:          voiceproto.ProtocolVersion,
				Type:       voiceproto.TypePlaybackAck,
				Epoch:      h.rec.Session.Epoch(),
				PlaybackID: playbackID,
				Generation: playbackGen,
				Seq:        lastSentSeq,
				Status:     voiceproto.PlaybackAckCompleted,
			}))
			h.sched.FlushAcks(ctx)

			settledAtt, err := h.client.VoicePlaybackAttempt.Get(ctx, attempts[0].ID)
			require.NoError(t, err)
			require.Equal(t, voiceplaybackattempt.StateCompleted, settledAtt.State)

			// Repeat poll must NOT spam the same digest offer or fall back to single-item speech.
			h.advance(70 * time.Second)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			calls2, _, _ := h.mock.snapshot()
			require.Equal(t, 1, calls2)

			// Metrics recorded 1 digest offer and 1 hold-time sample.
			snap := metrics.Snapshot()
			require.Equal(t, int64(1), snap.DigestOffers)
			require.Equal(t, int64(1), snap.HoldTimeCount)
			require.Greater(t, snap.HoldTimeTotalMs, int64(0))
		})
	}
}

func TestProactiveMetrics_CountersAndZeroPII(t *testing.T) {
	m := NewProactiveMetrics()

	// Exercise all hold-time buckets, clamping negative durations to 0.
	m.RecordHoldTime(-500 * time.Millisecond)
	m.RecordHoldTime(500 * time.Millisecond)
	m.RecordHoldTime(2 * time.Second)
	m.RecordHoldTime(10 * time.Second)
	m.RecordHoldTime(45 * time.Second)
	m.RecordHoldTime(3 * time.Minute)

	// Exercise closed-set interruption classification with PII-laden raw strings.
	m.RecordInterruptionRaw("barge_in_by_alice_secret_user_999")
	m.RecordInterruptionRaw("proactive_device_muted_laptop_bob")
	m.RecordInterruptionRaw("playback_lease_lost_gen_42")
	m.RecordInterruptionRaw("page_hidden_project_phoenix")
	m.RecordInterruptionRaw("proactive_prefs_changed")
	m.RecordInterruptionRaw("proactive_topic_closed")
	m.RecordInterruptionRaw("client_close")
	m.RecordInterruptionRaw("TOP_SECRET_SUMMARY_12345_BuildSecretAgent")

	// Exercise manual plays, refusals, and digest counters.
	m.RecordManualPlay()
	m.RecordManualPlay()
	m.RecordRefusal(ProactiveRefusalAlreadyClaimed)
	m.RecordRefusal(ProactiveRefusalRateLimited)
	m.RecordRefusal(ProactiveRefusalLeaseLost)
	m.RecordRefusal(ProactiveRefusalDuplicateSubmission)
	m.RecordDigestOffer()
	m.RecordDigestHighlightsRead()
	m.RecordDigestDefer()

	snap := m.Snapshot()
	require.Equal(t, int64(6), snap.HoldTimeCount)
	require.Equal(t, int64(180_000), snap.HoldTimeMaxMs)
	require.Equal(t, int64(2), snap.HoldTimeBuckets[ProactiveHoldUnder1500ms])
	require.Equal(t, int64(1), snap.HoldTimeBuckets[ProactiveHold1500msTo5s])
	require.Equal(t, int64(1), snap.HoldTimeBuckets[ProactiveHold5sTo30s])
	require.Equal(t, int64(1), snap.HoldTimeBuckets[ProactiveHold30sTo2m])
	require.Equal(t, int64(1), snap.HoldTimeBuckets[ProactiveHoldOver2m])

	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptBargeIn])
	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptMute])
	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptLeaseLoss])
	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptVisibility])
	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptPrefsChanged])
	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptTopicClosed])
	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptClientClose])
	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptOther])

	require.Equal(t, int64(2), snap.ManualPlays)
	require.Equal(t, int64(1), snap.ClaimRefusals[ProactiveRefusalAlreadyClaimed])
	require.Equal(t, int64(1), snap.ClaimRefusals[ProactiveRefusalRateLimited])
	require.Equal(t, int64(1), snap.ClaimRefusals[ProactiveRefusalLeaseLost])
	require.Equal(t, int64(1), snap.ClaimRefusals[ProactiveRefusalDuplicateSubmission])
	require.Equal(t, int64(1), snap.DigestOffers)
	require.Equal(t, int64(1), snap.DigestHighlightsRead)
	require.Equal(t, int64(1), snap.DigestDefers)

	// Hard privacy invariant: serialized JSON contains zero PII, zero message
	// content, zero sender/project/user strings.
	rawJSON, err := json.Marshal(snap)
	require.NoError(t, err)
	serialized := string(rawJSON)
	for _, forbidden := range []string{
		"alice", "bob", "secret", "TOP_SECRET", "BuildSecretAgent", "phoenix", "user_999",
	} {
		require.False(t, strings.Contains(strings.ToLower(serialized), strings.ToLower(forbidden)),
			"metric snapshot leaked forbidden string %q: %s", forbidden, serialized)
	}
}

func TestProactiveMetrics_ZeroValueSafe(t *testing.T) {
	var m ProactiveMetrics
	m.RecordHoldTime(2 * time.Second)
	m.RecordInterruption(ProactiveInterruptBargeIn)
	m.RecordRefusal(ProactiveRefusalRateLimited)
	m.RecordManualPlay()
	m.RecordDigestOffer()
	m.RecordDigestHighlightsRead()
	m.RecordDigestDefer()

	snap := m.Snapshot()
	require.Equal(t, int64(1), snap.HoldTimeCount)
	require.Equal(t, int64(1), snap.HoldTimeBuckets[ProactiveHold1500msTo5s])
	require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptBargeIn])
	require.Equal(t, int64(1), snap.ClaimRefusals[ProactiveRefusalRateLimited])
	require.Equal(t, int64(1), snap.ManualPlays)
	require.Equal(t, int64(1), snap.DigestOffers)
	require.Equal(t, int64(1), snap.DigestHighlightsRead)
	require.Equal(t, int64(1), snap.DigestDefers)
}

func TestProactiveHTTPHandler_ManualPlayRecordsMetric(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	u := h.seedUpdateWithTopic("manual-play-topic", "Check manual play metric", h.clock())

	metrics := NewProactiveMetrics()
	deps := &testProactiveDeps{
		store:  h.ps,
		userID: h.ownerID,
	}
	httpHandler := NewProactiveHTTPHandler(deps)
	httpHandler.SetMetrics(metrics)

	body := `{"action":"play","expected_revision":1}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/updates/"+u.ID+"/action", strings.NewReader(body))
	req.SetPathValue("id", u.ID)
	rec := httptest.NewRecorder()

	httpHandler.HandleUpdateAction(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	snap := metrics.Snapshot()
	require.Equal(t, int64(1), snap.ManualPlays)
	_ = ctx
}

type testProactiveDeps struct {
	store  ProactiveStore
	userID string
}

func (d *testProactiveDeps) ExperimentEnabled() bool { return true }
func (d *testProactiveDeps) Store() ProactiveStore   { return d.store }
func (d *testProactiveDeps) WithTx(_ context.Context, fn func(st store.Store, proactive ProactiveStore) error) error {
	return fn(nil, d.store)
}
func (d *testProactiveDeps) AdmitUserRequest(_ *http.Request) AdmitResult {
	return AdmitResult{
		Status:   http.StatusOK,
		Snapshot: AuthSnapshot{UserID: d.userID},
	}
}
func (d *testProactiveDeps) CheckOrigin(_ *http.Request) bool                              { return true }
func (d *testProactiveDeps) PublishWake(_ context.Context, _ string, _ ProactiveWakeEvent) {}
func (d *testProactiveDeps) CheckAgentCanMessageUser(_ context.Context, _ *store.Agent, _ string) (bool, error) {
	return true, nil
}
func (d *testProactiveDeps) VerifyPendingDecision(_ context.Context, _, _, _, _, _ string) (bool, error) {
	return true, nil
}
func (d *testProactiveDeps) EnsurePersonalDelegate(_ context.Context, _ string) (*store.PersonalDelegate, error) {
	return nil, nil
}
func (d *testProactiveDeps) VerifyUpdateSourceAccess(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
	return SourceAccessResult{
		Allowed:         true,
		SenderAgentSlug: u.SenderAgentSlug,
		ProjectSlug:     u.ProjectSlug,
	}, nil
}
