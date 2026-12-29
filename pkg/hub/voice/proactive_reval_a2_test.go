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
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type capturingReplyRenderer struct {
	mu       sync.Mutex
	requests []replyrender.Request
	spoken   string
}

func (r *capturingReplyRenderer) Render(_ context.Context, _ string, req replyrender.Request) replyrender.Result {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	spoken := r.spoken
	r.mu.Unlock()
	if spoken == "" {
		spoken = "Scout from atlas says to approve the budget by Friday."
	}
	return replyrender.Result{
		Outcome:   replyrender.OutcomeSummarized,
		IsSummary: true,
		Spoken:    spoken,
		Caption:   spoken,
	}
}

func (r *capturingReplyRenderer) snapshot() []replyrender.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]replyrender.Request, len(r.requests))
	copy(out, r.requests)
	return out
}

func TestProactiveScheduler_SingleItem_ProjectScopeRevalidation(t *testing.T) {
	ctx := context.Background()

	t.Run("project_scope_none_blocks_single_item", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.ProjectScope = store.VoiceProactiveProjectScopeNone
		})

		h.seedUpdate("Fresh update under project_scope=none", h.clock())
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "project_scope=none must block single-item speech")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonProjectScopePolicy.String()])
	})

	t.Run("project_scope_selected_excludes_unlisted_project", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		otherProj := uuid.NewString()
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.ProjectScope = store.VoiceProactiveProjectScopeSelected
			p.AllowedProjectIDs = []string{otherProj}
		})

		h.seedUpdate("Fresh update in unlisted project", h.clock())
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "project_scope=selected must exclude unlisted project")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonProjectScopePolicy.String()])
	})

	t.Run("project_scope_narrowed_before_claim_aborts_playback", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		otherProj := uuid.NewString()
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 1 {
				// Narrow ProjectScope after pre-synthesis check, before claim revalidate.
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
					p.ProjectScope = store.VoiceProactiveProjectScopeSelected
					p.AllowedProjectIDs = []string{otherProj}
				})
			}
		}

		h.seedUpdate("Fresh update narrowed mid-flight", h.clock())
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		for _, it := range h.rec.Session.DrainOutboundOrdered() {
			_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
			require.False(t, isStart, "no playback.start may emit when ProjectScope narrows before claim")
		}
		require.GreaterOrEqual(t, h.sched.GateReasonCounts()[GateReasonProjectScopePolicy.String()], int64(1))
	})
}

func TestProactiveScheduler_SingleItem_AgentScopeRevalidation(t *testing.T) {
	ctx := context.Background()

	t.Run("agent_scope_selected_excludes_unlisted_agent", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		otherAgent := uuid.NewString()
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.AgentScope = store.VoiceProactiveAgentScopeSelected
			p.AllowedAgentIDs = []string{otherAgent}
		})

		h.seedUpdate("Fresh update from unlisted agent", h.clock())
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "agent_scope=selected must exclude unlisted agent")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonAgentScopePolicy.String()])
	})

	t.Run("agent_scope_narrowed_before_claim_aborts_playback", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		otherAgent := uuid.NewString()
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 1 {
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
					p.AgentScope = store.VoiceProactiveAgentScopeSelected
					p.AllowedAgentIDs = []string{otherAgent}
				})
			}
		}

		h.seedUpdate("Fresh update agent narrowed mid-flight", h.clock())
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		for _, it := range h.rec.Session.DrainOutboundOrdered() {
			_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
			require.False(t, isStart, "no playback.start may emit when AgentScope narrows before claim")
		}
		require.GreaterOrEqual(t, h.sched.GateReasonCounts()[GateReasonAgentScopePolicy.String()], int64(1))
	})
}

func TestProactiveScheduler_SingleItem_DecisionNotPendingRevalidation(t *testing.T) {
	ctx := context.Background()

	seedDecision := func(t *testing.T, h *parityHarness) *store.VoiceProactiveUpdate {
		t.Helper()
		msgID := uuid.NewString()
		u, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + msgID,
			SourceMessageID:      msgID,
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        h.agentID,
			SenderAgentSlug:      "Design",
			ProjectSlug:          "Atlas",
			Category:             store.VoiceProactiveCategoryDecision,
			DecisionID:           uuid.NewString(),
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              "Approve rollout?",
			DeliveryStatus:       store.VoiceProactiveStatusPending,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)
		return u
	}

	t.Run("non_pending_decision_blocked_pre_synthesis", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.accessResult = SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: "Design",
			ProjectSlug:     "Atlas",
			DecisionStatus:  "approved",
		}
		seedDecision(t, h)
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "non-pending decision must not synthesize")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonDecisionNotPending.String()])
	})

	t.Run("decision_resolved_before_claim_aborts_playback", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.accessResult = SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: "Design",
			ProjectSlug:     "Atlas",
			DecisionStatus:  "pending",
		}
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 1 {
				h.mu.Lock()
				h.accessResult.DecisionStatus = "approved"
				h.mu.Unlock()
			}
		}
		seedDecision(t, h)
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		for _, it := range h.rec.Session.DrainOutboundOrdered() {
			_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
			require.False(t, isStart, "no playback.start may emit when decision resolves before claim")
		}
		require.GreaterOrEqual(t, h.sched.GateReasonCounts()[GateReasonDecisionNotPending.String()], int64(1))
	})

	t.Run("decision_with_id_empty_status_blocked_pre_synth_and_midflight", func(t *testing.T) {
		// 1. Pre-synthesis empty DecisionStatus on a row with DecisionID must fail closed.
		h := newParityHarness(t, "gemini", false, "")
		h.accessResult = SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: "Design",
			ProjectSlug:     "Atlas",
			DecisionStatus:  "",
		}
		seedDecision(t, h)
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "empty DecisionStatus on decision row with DecisionID must not synthesize")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonDecisionNotPending.String()])

		// 2. Mid-flight loss from "pending" to "" before claim must abort playback.
		h2 := newParityHarness(t, "gemini", false, "")
		h2.accessResult = SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: "Design",
			ProjectSlug:     "Atlas",
			DecisionStatus:  "pending",
		}
		h2.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 1 {
				h2.mu.Lock()
				h2.accessResult.DecisionStatus = ""
				h2.mu.Unlock()
			}
		}
		seedDecision(t, h2)
		h2.advance(2 * time.Second)

		require.False(t, h2.sched.EvaluateAndSpeak(ctx))
		for _, it := range h2.rec.Session.DrainOutboundOrdered() {
			_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
			require.False(t, isStart, "no playback.start may emit when DecisionStatus drops to empty before claim")
		}
		require.GreaterOrEqual(t, h2.sched.GateReasonCounts()[GateReasonDecisionNotPending.String()], int64(1))
	})
}

func TestProactiveScheduler_RenderProactiveSummary_SenderCollides(t *testing.T) {
	ctx := context.Background()

	t.Run("same_sender_slug_in_different_authorized_project_sets_sender_collides", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		capRend := &capturingReplyRenderer{}
		h.sched.replyRenderer = capRend
		h.sched.replyRendererEnabled = func() bool { return true }

		otherProjID := uuid.NewString()
		otherAgentID := uuid.NewString()
		// Seed a prior spoken update from another "scout" agent in a different project ("orion").
		_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            otherProjID,
			SenderAgentID:        otherAgentID,
			SenderAgentSlug:      "scout",
			ProjectSlug:          "orion",
			Category:             store.VoiceProactiveCategoryCompletion,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              "Orion build finished.",
			DeliveryStatus:       store.VoiceProactiveStatusSpoken,
			AttemptState:         store.VoiceProactiveAttemptCompleted,
			CreatedAt:            h.clock().Add(-10 * time.Minute),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.ProjectID == otherProjID {
				return SourceAccessResult{
					Allowed:         true,
					SenderAgentSlug: "scout",
					ProjectSlug:     "orion",
				}, nil
			}
			return SourceAccessResult{
				Allowed:            true,
				SenderAgentSlug:    "scout",
				ProjectSlug:        "atlas",
				FullBodyAuthorized: true,
				SourceMessageBody:  proactiveLongFullBody,
			}, nil
		}

		// Seed fresh update from "scout" in "atlas".
		_, err = h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        h.agentID,
			SenderAgentSlug:      "scout",
			ProjectSlug:          "atlas",
			Category:             store.VoiceProactiveCategoryBlocker,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              proactiveShortPreview,
			DeliveryStatus:       store.VoiceProactiveStatusPending,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		h.advance(2 * time.Second)
		require.True(t, h.sched.EvaluateAndSpeak(ctx))

		reqs := capRend.snapshot()
		require.Len(t, reqs, 1)
		require.True(t, reqs[0].SenderCollides, "same sender slug in different authorized project must set SenderCollides=true")
	})

	t.Run("no_collision_when_only_same_project_or_unauthorized_other_project", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		capRend := &capturingReplyRenderer{}
		h.sched.replyRenderer = capRend
		h.sched.replyRendererEnabled = func() bool { return true }

		otherProjID := uuid.NewString()
		otherAgentID := uuid.NewString()
		// Seed a prior update from "scout" in another project whose access is now revoked.
		_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            otherProjID,
			SenderAgentID:        otherAgentID,
			SenderAgentSlug:      "scout",
			ProjectSlug:          "revoked-proj",
			Category:             store.VoiceProactiveCategoryCompletion,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              "Revoked project update.",
			DeliveryStatus:       store.VoiceProactiveStatusSpoken,
			AttemptState:         store.VoiceProactiveAttemptCompleted,
			CreatedAt:            h.clock().Add(-10 * time.Minute),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.ProjectID == otherProjID {
				return SourceAccessResult{Allowed: false}, nil
			}
			return SourceAccessResult{
				Allowed:            true,
				SenderAgentSlug:    "scout",
				ProjectSlug:        "atlas",
				FullBodyAuthorized: true,
				SourceMessageBody:  proactiveLongFullBody,
			}, nil
		}

		_, err = h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        h.agentID,
			SenderAgentSlug:      "scout",
			ProjectSlug:          "atlas",
			Category:             store.VoiceProactiveCategoryBlocker,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              proactiveShortPreview,
			DeliveryStatus:       store.VoiceProactiveStatusPending,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		h.advance(2 * time.Second)
		require.True(t, h.sched.EvaluateAndSpeak(ctx))

		reqs := capRend.snapshot()
		require.Len(t, reqs, 1)
		require.False(t, reqs[0].SenderCollides, "unauthorized other-project sender must not trigger SenderCollides")
	})

	t.Run("manual_play_sets_sender_collides_for_different_authorized_project", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		capRend := &capturingReplyRenderer{}
		h.sched.replyRenderer = capRend
		h.sched.replyRendererEnabled = func() bool { return true }

		otherProjID := uuid.NewString()
		otherAgentID := uuid.NewString()
		_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            otherProjID,
			SenderAgentID:        otherAgentID,
			SenderAgentSlug:      "scout",
			ProjectSlug:          "orion",
			Category:             store.VoiceProactiveCategoryCompletion,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              "Orion build finished.",
			DeliveryStatus:       store.VoiceProactiveStatusSpoken,
			AttemptState:         store.VoiceProactiveAttemptCompleted,
			CreatedAt:            h.clock().Add(-10 * time.Minute),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.ProjectID == otherProjID {
				return SourceAccessResult{
					Allowed:         true,
					SenderAgentSlug: "scout",
					ProjectSlug:     "orion",
				}, nil
			}
			return SourceAccessResult{
				Allowed:            true,
				SenderAgentSlug:    "scout",
				ProjectSlug:        "atlas",
				FullBodyAuthorized: true,
				SourceMessageBody:  proactiveLongFullBody,
			}, nil
		}

		target, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        h.agentID,
			SenderAgentSlug:      "scout",
			ProjectSlug:          "atlas",
			Category:             store.VoiceProactiveCategoryBlocker,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              proactiveShortPreview,
			DeliveryStatus:       store.VoiceProactiveStatusCardOnly,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, target.ID, target.Revision, bindingForHarness(h))
		wakes := deps.drainWakes()
		require.Len(t, wakes, 1)
		require.True(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))

		reqs := capRend.snapshot()
		require.Len(t, reqs, 1)
		require.True(t, reqs[0].SenderCollides, "manual Play renderProactiveSummary must pass SenderCollides=true")
	})

	t.Run("primary_focus_same_sender_different_project_sets_sender_collides", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		capRend := &capturingReplyRenderer{}
		h.sched.replyRenderer = capRend
		h.sched.replyRendererEnabled = func() bool { return true }
		h.rec.Session.SetPrimaryFocus(voiceproto.PrimaryFocusRef{
			AgentID: uuid.NewString(),
			Label:   "scout",
			Project: "orion",
		})
		h.accessResult = SourceAccessResult{
			Allowed:            true,
			SenderAgentSlug:    "scout",
			ProjectSlug:        "atlas",
			FullBodyAuthorized: true,
			SourceMessageBody:  proactiveLongFullBody,
		}

		_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        h.agentID,
			SenderAgentSlug:      "scout",
			ProjectSlug:          "atlas",
			Category:             store.VoiceProactiveCategoryBlocker,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              proactiveShortPreview,
			DeliveryStatus:       store.VoiceProactiveStatusPending,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		h.advance(2 * time.Second)
		require.True(t, h.sched.EvaluateAndSpeak(ctx))

		reqs := capRend.snapshot()
		require.Len(t, reqs, 1)
		require.True(t, reqs[0].SenderCollides, "PrimaryFocus with same sender slug in another project must set SenderCollides=true")
	})

	t.Run("renamed_sender_in_other_project_sets_sender_collides", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		capRend := &capturingReplyRenderer{}
		h.sched.replyRenderer = capRend
		h.sched.replyRendererEnabled = func() bool { return true }

		otherProjID := uuid.NewString()
		otherAgentID := uuid.NewString()
		// Stored slug is stale ("legacy-bot"), while live verifyAccess resolves "scout".
		_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            otherProjID,
			SenderAgentID:        otherAgentID,
			SenderAgentSlug:      "legacy-bot",
			ProjectSlug:          "orion",
			Category:             store.VoiceProactiveCategoryCompletion,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              "Renamed agent update.",
			DeliveryStatus:       store.VoiceProactiveStatusSpoken,
			AttemptState:         store.VoiceProactiveAttemptCompleted,
			CreatedAt:            h.clock().Add(-10 * time.Minute),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.ProjectID == otherProjID {
				return SourceAccessResult{
					Allowed:         true,
					SenderAgentSlug: "scout",
					ProjectSlug:     "orion",
				}, nil
			}
			return SourceAccessResult{
				Allowed:            true,
				SenderAgentSlug:    "scout",
				ProjectSlug:        "atlas",
				FullBodyAuthorized: true,
				SourceMessageBody:  proactiveLongFullBody,
			}, nil
		}

		_, err = h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        h.agentID,
			SenderAgentSlug:      "scout",
			ProjectSlug:          "atlas",
			Category:             store.VoiceProactiveCategoryBlocker,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              proactiveShortPreview,
			DeliveryStatus:       store.VoiceProactiveStatusPending,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		h.advance(2 * time.Second)
		require.True(t, h.sched.EvaluateAndSpeak(ctx))

		reqs := capRend.snapshot()
		require.Len(t, reqs, 1)
		require.True(t, reqs[0].SenderCollides, "renamed live sender in another authorized project must set SenderCollides=true")
	})

	t.Run("authorized_match_beyond_page_1_sets_sender_collides_and_unauthorized_does_not", func(t *testing.T) {
		for _, otherAuthorized := range []bool{true, false} {
			name := "unauthorized_page2_control"
			if otherAuthorized {
				name = "authorized_page2_match"
			}
			t.Run(name, func(t *testing.T) {
				h := newParityHarness(t, "gemini", false, "")
				capRend := &capturingReplyRenderer{}
				h.sched.replyRenderer = capRend
				h.sched.replyRendererEnabled = func() bool { return true }

				// Seed 105 spoken rows in the same project so the colliding row lands beyond page 1 (>100 rows).
				for i := 0; i < 105; i++ {
					_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
						OwnerUserID:          h.ownerID,
						SourceKey:            "message:" + uuid.NewString(),
						SourceMessageID:      uuid.NewString(),
						SourceConversationID: uuid.NewString(),
						ProjectID:            h.projectID,
						SenderAgentID:        h.agentID,
						SenderAgentSlug:      "scout",
						ProjectSlug:          "atlas",
						Category:             store.VoiceProactiveCategoryCompletion,
						TopicState:           store.VoiceProactiveTopicOpen,
						Summary:              "Same-project filler.",
						DeliveryStatus:       store.VoiceProactiveStatusSpoken,
						AttemptState:         store.VoiceProactiveAttemptCompleted,
						CreatedAt:            h.clock().Add(-time.Duration(200-i) * time.Second),
						ExpiresAt:            h.clock().Add(24 * time.Hour),
					})
					require.NoError(t, err)
				}

				otherProjID := uuid.NewString()
				otherAgentID := uuid.NewString()
				_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
					OwnerUserID:          h.ownerID,
					SourceKey:            "message:" + uuid.NewString(),
					SourceMessageID:      uuid.NewString(),
					SourceConversationID: uuid.NewString(),
					ProjectID:            otherProjID,
					SenderAgentID:        otherAgentID,
					SenderAgentSlug:      "scout",
					ProjectSlug:          "orion",
					Category:             store.VoiceProactiveCategoryCompletion,
					TopicState:           store.VoiceProactiveTopicOpen,
					Summary:              "Page 2 other-project update.",
					DeliveryStatus:       store.VoiceProactiveStatusSpoken,
					AttemptState:         store.VoiceProactiveAttemptCompleted,
					CreatedAt:            h.clock().Add(-10 * time.Second),
					ExpiresAt:            h.clock().Add(24 * time.Hour),
				})
				require.NoError(t, err)

				var otherChecks atomic.Int64
				h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
					if u.ProjectID == otherProjID {
						otherChecks.Add(1)
						return SourceAccessResult{
							Allowed:         otherAuthorized,
							SenderAgentSlug: "scout",
							ProjectSlug:     "orion",
						}, nil
					}
					return SourceAccessResult{
						Allowed:            true,
						SenderAgentSlug:    "scout",
						ProjectSlug:        "atlas",
						FullBodyAuthorized: true,
						SourceMessageBody:  proactiveLongFullBody,
					}, nil
				}

				_, err = h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
					OwnerUserID:          h.ownerID,
					SourceKey:            "message:" + uuid.NewString(),
					SourceMessageID:      uuid.NewString(),
					SourceConversationID: uuid.NewString(),
					ProjectID:            h.projectID,
					SenderAgentID:        h.agentID,
					SenderAgentSlug:      "scout",
					ProjectSlug:          "atlas",
					Category:             store.VoiceProactiveCategoryBlocker,
					TopicState:           store.VoiceProactiveTopicOpen,
					Summary:              proactiveShortPreview,
					DeliveryStatus:       store.VoiceProactiveStatusPending,
					AttemptState:         store.VoiceProactiveAttemptNone,
					CreatedAt:            h.clock(),
					ExpiresAt:            h.clock().Add(24 * time.Hour),
				})
				require.NoError(t, err)

				h.advance(2 * time.Second)
				require.True(t, h.sched.EvaluateAndSpeak(ctx))

				reqs := capRend.snapshot()
				require.Len(t, reqs, 1)
				require.Equal(t, int64(1), otherChecks.Load(), "same-project filler rows must not trigger extra verifyAccess calls")
				require.Equal(t, otherAuthorized, reqs[0].SenderCollides)
			})
		}
	})

	t.Run("truncated_or_error_lookup_fails_closed_with_bounded_cost", func(t *testing.T) {
		t.Run("list_error_fails_closed", func(t *testing.T) {
			h := newParityHarness(t, "gemini", false, "")
			capRend := &capturingReplyRenderer{}
			h.sched.replyRenderer = capRend
			h.sched.replyRendererEnabled = func() bool { return true }
			h.sched.store = &listUpdatesFaultStore{
				ProactiveStore: h.ps,
				listFn: func(_ context.Context, _ string, _ store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
					return nil, errors.New("db unavailable")
				},
			}
			h.accessResult = SourceAccessResult{
				Allowed:            true,
				SenderAgentSlug:    "scout",
				ProjectSlug:        "atlas",
				FullBodyAuthorized: true,
				SourceMessageBody:  proactiveLongFullBody,
			}

			_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
				OwnerUserID:          h.ownerID,
				SourceKey:            "message:" + uuid.NewString(),
				SourceMessageID:      uuid.NewString(),
				SourceConversationID: uuid.NewString(),
				ProjectID:            h.projectID,
				SenderAgentID:        h.agentID,
				SenderAgentSlug:      "scout",
				ProjectSlug:          "atlas",
				Category:             store.VoiceProactiveCategoryBlocker,
				TopicState:           store.VoiceProactiveTopicOpen,
				Summary:              proactiveShortPreview,
				DeliveryStatus:       store.VoiceProactiveStatusPending,
				AttemptState:         store.VoiceProactiveAttemptNone,
				CreatedAt:            h.clock(),
				ExpiresAt:            h.clock().Add(24 * time.Hour),
			})
			require.NoError(t, err)

			h.advance(2 * time.Second)
			require.True(t, h.sched.EvaluateAndSpeak(ctx))

			reqs := capRend.snapshot()
			require.Len(t, reqs, 1)
			require.True(t, reqs[0].SenderCollides, "ListUpdates error must fail closed to SenderCollides=true")
		})

		t.Run("page_cap_truncation_fails_closed_with_bounded_pages", func(t *testing.T) {
			h := newParityHarness(t, "gemini", false, "")
			capRend := &capturingReplyRenderer{}
			h.sched.replyRenderer = capRend
			h.sched.replyRendererEnabled = func() bool { return true }

			var listCalls atomic.Int64
			h.sched.store = &listUpdatesFaultStore{
				ProactiveStore: h.ps,
				listFn: func(_ context.Context, _ string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
					listCalls.Add(1)
					limit := opts.Limit
					if limit <= 0 {
						limit = 100
					}
					rows := make([]*store.VoiceProactiveUpdate, limit)
					for i := 0; i < limit; i++ {
						rows[i] = &store.VoiceProactiveUpdate{
							ID:              uuid.NewString(),
							ProjectID:       h.projectID,
							SenderAgentID:   h.agentID,
							SenderAgentSlug: "scout",
							ProjectSlug:     "atlas",
							CursorSeq:       opts.Cursor + int64(i) + 1,
						}
					}
					return rows, nil
				},
			}
			h.accessResult = SourceAccessResult{
				Allowed:            true,
				SenderAgentSlug:    "scout",
				ProjectSlug:        "atlas",
				FullBodyAuthorized: true,
				SourceMessageBody:  proactiveLongFullBody,
			}

			_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
				OwnerUserID:          h.ownerID,
				SourceKey:            "message:" + uuid.NewString(),
				SourceMessageID:      uuid.NewString(),
				SourceConversationID: uuid.NewString(),
				ProjectID:            h.projectID,
				SenderAgentID:        h.agentID,
				SenderAgentSlug:      "scout",
				ProjectSlug:          "atlas",
				Category:             store.VoiceProactiveCategoryBlocker,
				TopicState:           store.VoiceProactiveTopicOpen,
				Summary:              proactiveShortPreview,
				DeliveryStatus:       store.VoiceProactiveStatusPending,
				AttemptState:         store.VoiceProactiveAttemptNone,
				CreatedAt:            h.clock(),
				ExpiresAt:            h.clock().Add(24 * time.Hour),
			})
			require.NoError(t, err)

			h.advance(2 * time.Second)
			require.True(t, h.sched.EvaluateAndSpeak(ctx))

			reqs := capRend.snapshot()
			require.Len(t, reqs, 1)
			require.True(t, reqs[0].SenderCollides, "truncated pagination beyond cap must fail closed to SenderCollides=true")
			require.LessOrEqual(t, listCalls.Load(), int64(5), "pagination cost must remain strictly bounded")
		})
	})
}

type listUpdatesFaultStore struct {
	ProactiveStore
	listFn func(ctx context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error)
}

func (s *listUpdatesFaultStore) ListUpdates(ctx context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
	return s.listFn(ctx, ownerUserID, opts)
}

func TestProactiveManualPlay_ScopeAndDecisionRevalidation(t *testing.T) {
	ctx := context.Background()

	t.Run("project_scope_none_blocks_manual_play", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.ProjectScope = store.VoiceProactiveProjectScopeNone
		})
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Card outside project scope", h.clock())

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
		wakes := deps.drainWakes()
		require.Len(t, wakes, 1)
		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))

		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "project_scope=none must block manual Play")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonProjectScopePolicy.String()])
	})

	t.Run("agent_scope_selected_blocks_unlisted_agent_on_manual_play", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		otherAgent := uuid.NewString()
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.AgentScope = store.VoiceProactiveAgentScopeSelected
			p.AllowedAgentIDs = []string{otherAgent}
		})
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Card outside agent scope", h.clock())

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
		wakes := deps.drainWakes()
		require.Len(t, wakes, 1)
		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))

		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "agent_scope=selected must block unlisted agent on manual Play")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonAgentScopePolicy.String()])
	})

	t.Run("non_pending_decision_blocks_manual_play_and_midflight_resolution_aborts", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		msgID := uuid.NewString()
		u, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + msgID,
			SourceMessageID:      msgID,
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        h.agentID,
			SenderAgentSlug:      "Design",
			ProjectSlug:          "Atlas",
			Category:             store.VoiceProactiveCategoryDecision,
			DecisionID:           uuid.NewString(),
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              "Approve rollout?",
			DeliveryStatus:       store.VoiceProactiveStatusCardOnly,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		// 1. Pre-synthesis non-pending decision blocked.
		h.accessResult = SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: "Design",
			ProjectSlug:     "Atlas",
			DecisionStatus:  "approved",
		}
		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		uAfter := postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
		wakes := deps.drainWakes()
		require.Len(t, wakes, 1)
		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "non-pending decision must block manual Play before synthesis")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonDecisionNotPending.String()])

		// 2. Mid-flight decision resolution between pre-synth and claim revalidate aborts playback.
		h.mu.Lock()
		h.accessResult.DecisionStatus = "pending"
		h.verifyCalls = 0
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 1 {
				h.mu.Lock()
				h.accessResult.DecisionStatus = "approved"
				h.mu.Unlock()
			}
		}
		h.mu.Unlock()

		postPlayAction(t, httpHandler, uAfter.ID, uAfter.Revision, bindingForHarness(h))
		wakes2 := deps.drainWakes()
		require.Len(t, wakes2, 1)
		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes2[0]))
		for _, it := range h.rec.Session.DrainOutboundOrdered() {
			_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
			require.False(t, isStart, "no playback.start may emit when decision resolves before manual Play claim")
		}
		require.GreaterOrEqual(t, h.sched.GateReasonCounts()[GateReasonDecisionNotPending.String()], int64(2))
	})

	t.Run("midflight_scope_narrowing_aborts_manual_play_before_claim", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		otherProj := uuid.NewString()
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Card narrowed mid-flight", h.clock())
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 1 {
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
					p.ProjectScope = store.VoiceProactiveProjectScopeSelected
					p.AllowedProjectIDs = []string{otherProj}
				})
			}
		}

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
		wakes := deps.drainWakes()
		require.Len(t, wakes, 1)
		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
		for _, it := range h.rec.Session.DrainOutboundOrdered() {
			_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
			require.False(t, isStart, "no playback.start may emit when ProjectScope narrows before manual Play claim")
		}
		require.GreaterOrEqual(t, h.sched.GateReasonCounts()[GateReasonProjectScopePolicy.String()], int64(1))
	})

	t.Run("manual_play_still_bypasses_muted_agent_and_category_when_in_scope", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.MutedAgentIDs = []string{h.agentID}
			p.AllowedCategories = []string{store.VoiceProactiveCategoryCompletion}
		})
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Muted agent blocker card in scope", h.clock())

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
		wakes := deps.drainWakes()
		require.Len(t, wakes, 1)
		require.True(t, dispatchProactiveWake(ctx, h.sched, wakes[0]), "manual Play must preserve source mute/category bypass when scope & access allow")
	})

	t.Run("prefs_changed_narrowing_scope_interrupts_active_manual_playback", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		u := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Active manual card", h.clock())

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
		wakes := deps.drainWakes()
		require.Len(t, wakes, 1)
		require.True(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
		require.True(t, h.sched.IsBusy(), "manual playback should be active before prefs_changed")

		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.ProjectScope = store.VoiceProactiveProjectScopeNone
		})
		h.sched.HandleWake(ctx, ProactiveWakeEvent{Kind: "prefs_changed"})
		require.False(t, h.sched.IsBusy(), "narrowing ProjectScope must interrupt active manual playback")
	})

	t.Run("decision_with_id_empty_status_blocked_pre_synth_and_midflight_on_manual_play", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		msgID := uuid.NewString()
		u, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + msgID,
			SourceMessageID:      msgID,
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        h.agentID,
			SenderAgentSlug:      "Design",
			ProjectSlug:          "Atlas",
			Category:             store.VoiceProactiveCategoryDecision,
			DecisionID:           uuid.NewString(),
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              "Approve rollout?",
			DeliveryStatus:       store.VoiceProactiveStatusCardOnly,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)

		// 1. Pre-synthesis empty DecisionStatus on a row with DecisionID must fail closed.
		h.accessResult = SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: "Design",
			ProjectSlug:     "Atlas",
			DecisionStatus:  "",
		}
		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		uAfter := postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
		wakes := deps.drainWakes()
		require.Len(t, wakes, 1)
		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes[0]))
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 0, calls, "empty DecisionStatus must block manual Play before synthesis")
		require.Equal(t, int64(1), h.sched.GateReasonCounts()[GateReasonDecisionNotPending.String()])

		// 2. Mid-flight loss from "pending" to "" before claim must abort playback.
		h.mu.Lock()
		h.accessResult.DecisionStatus = "pending"
		h.verifyCalls = 0
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 1 {
				h.mu.Lock()
				h.accessResult.DecisionStatus = ""
				h.mu.Unlock()
			}
		}
		h.mu.Unlock()

		postPlayAction(t, httpHandler, uAfter.ID, uAfter.Revision, bindingForHarness(h))
		wakes2 := deps.drainWakes()
		require.Len(t, wakes2, 1)
		require.False(t, dispatchProactiveWake(ctx, h.sched, wakes2[0]))
		for _, it := range h.rec.Session.DrainOutboundOrdered() {
			_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
			require.False(t, isStart, "no playback.start may emit when DecisionStatus drops to empty before manual Play claim")
		}
		require.GreaterOrEqual(t, h.sched.GateReasonCounts()[GateReasonDecisionNotPending.String()], int64(2))
	})
}
