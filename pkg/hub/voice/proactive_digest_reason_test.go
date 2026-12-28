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
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const digestReasonSentinelSummary = "Confidential Atlas release secret payload"

func seedDigestCatchUpUpdate(
	t *testing.T,
	h *parityHarness,
	projectID, agentID, category, topic, summary string,
) *store.VoiceProactiveUpdate {
	t.Helper()
	if projectID == "" {
		projectID = h.projectID
	}
	if agentID == "" {
		agentID = h.agentID
	}
	if category == "" {
		category = store.VoiceProactiveCategoryBlocker
	}
	u := &store.VoiceProactiveUpdate{
		OwnerUserID:          h.ownerID,
		SourceKey:            "message:" + uuid.NewString(),
		SourceMessageID:      uuid.NewString(),
		SourceConversationID: uuid.NewString(),
		ProjectID:            projectID,
		SenderAgentID:        agentID,
		SenderAgentSlug:      "Build",
		ProjectSlug:          "Atlas",
		Category:             category,
		Topic:                topic,
		TopicRevision:        1,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              summary,
		DeliveryStatus:       store.VoiceProactiveStatusCatchUp,
		AttemptState:         store.VoiceProactiveAttemptNone,
		CreatedAt:            h.clock().Add(-5 * time.Minute),
		ExpiresAt:            h.clock().Add(24 * time.Hour),
	}
	if category == store.VoiceProactiveCategoryDecision {
		u.DecisionID = uuid.NewString()
	}
	created, err := h.ps.CreateUpdate(context.Background(), u)
	require.NoError(t, err)
	return created
}

func requireNoReasonOrMetricsLeak(t *testing.T, h *parityHarness, extraNeedles ...string) {
	t.Helper()
	gateJSON, err := json.Marshal(h.sched.GateReasonCounts())
	require.NoError(t, err)
	metricsJSON, err := json.Marshal(h.sched.Metrics().Snapshot())
	require.NoError(t, err)
	combined := strings.ToLower(string(gateJSON) + " " + string(metricsJSON))

	needles := append([]string{
		digestReasonSentinelSummary,
		"confidential",
		"atlas",
		"payload",
		h.ownerID,
		h.projectID,
		h.agentID,
		h.deviceID,
		h.installationID,
		"injected-secret-error",
	}, extraNeedles...)
	for _, needle := range needles {
		if needle == "" {
			continue
		}
		require.NotContains(t, combined, strings.ToLower(needle),
			"counters leaked %q: gate=%s metrics=%s", needle, string(gateJSON), string(metricsJSON))
	}
}

// TestProactiveDigest_EligibilityAndSuppressionReasons verifies that each
// digest-stage exclusion records its exact closed, content-free reason code,
// emits nothing (zero synthesis, zero outbound audio), and never conflates
// source_access_error with source_access_denied.
func TestProactiveDigest_EligibilityAndSuppressionReasons(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		category string
		setup    func(t *testing.T, h *parityHarness, u *store.VoiceProactiveUpdate)
		wantCode string
	}{
		{
			name: "suppressed_muted_sender",
			setup: func(t *testing.T, h *parityHarness, u *store.VoiceProactiveUpdate) {
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
					p.MutedAgentIDs = []string{u.SenderAgentID}
				})
			},
			wantCode: "suppressed",
		},
		{
			name: "category_policy",
			setup: func(t *testing.T, h *parityHarness, _ *store.VoiceProactiveUpdate) {
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
					p.AllowedCategories = []string{store.VoiceProactiveCategoryCompletion}
				})
			},
			wantCode: "category_policy",
		},
		{
			name: "project_scope_none",
			setup: func(t *testing.T, h *parityHarness, _ *store.VoiceProactiveUpdate) {
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
					p.ProjectScope = store.VoiceProactiveProjectScopeNone
				})
			},
			wantCode: "project_scope_policy",
		},
		{
			name: "project_scope_selected_mismatch",
			setup: func(t *testing.T, h *parityHarness, _ *store.VoiceProactiveUpdate) {
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
					p.ProjectScope = store.VoiceProactiveProjectScopeSelected
					p.AllowedProjectIDs = []string{uuid.NewString()}
				})
			},
			wantCode: "project_scope_policy",
		},
		{
			name: "agent_scope_selected_mismatch",
			setup: func(t *testing.T, h *parityHarness, _ *store.VoiceProactiveUpdate) {
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
					p.AgentScope = store.VoiceProactiveAgentScopeSelected
					p.AllowedAgentIDs = []string{uuid.NewString()}
				})
			},
			wantCode: "agent_scope_policy",
		},
		{
			name: "source_access_denied",
			setup: func(t *testing.T, h *parityHarness, _ *store.VoiceProactiveUpdate) {
				h.sched.verifyAccess = func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
					return SourceAccessResult{Allowed: false}, nil
				}
			},
			wantCode: "source_access_denied",
		},
		{
			name: "source_access_error_distinct_from_denied",
			setup: func(t *testing.T, h *parityHarness, _ *store.VoiceProactiveUpdate) {
				h.sched.verifyAccess = func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
					return SourceAccessResult{}, errors.New("injected-secret-error")
				}
			},
			wantCode: "source_access_error",
		},
		{
			name:     "decision_not_pending",
			category: store.VoiceProactiveCategoryDecision,
			setup: func(t *testing.T, h *parityHarness, _ *store.VoiceProactiveUpdate) {
				h.sched.verifyAccess = func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
					return SourceAccessResult{Allowed: true, DecisionStatus: "approved"}, nil
				}
			},
			wantCode: "decision_not_pending",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			h := newParityHarness(t, "gemini", false, "")
			h.sched.metrics = NewProactiveMetrics()
			u := seedDigestCatchUpUpdate(t, h, "", "", tc.category, "secret-topic-1", digestReasonSentinelSummary)
			h.advance(2 * time.Second)
			tc.setup(t, h, u)

			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			require.Equal(t, map[string]int64{tc.wantCode: 1}, h.sched.GateReasonCounts())
			require.Empty(t, h.sched.Metrics().Snapshot().ClaimRefusals)
			requireNoSynthesis(t, h)
			requireNoEmission(t, h)
			requireNoReasonOrMetricsLeak(t, h, u.ID, "secret-topic-1")
		})
	}
}

// TestProactiveDigest_AlreadyOfferedSuppressedOncePerRetry verifies that
// repeating an already-offered digest records digest_already_offered once per
// suppressed retry with zero additional synthesis or single-item fallback.
func TestProactiveDigest_AlreadyOfferedSuppressedOncePerRetry(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	h.sched.metrics = NewProactiveMetrics()

	u1 := seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "t1", digestReasonSentinelSummary)
	u2 := seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryCompletion, "t2", digestReasonSentinelSummary)
	h.advance(2 * time.Second)

	require.True(t, h.sched.EvaluateAndSpeak(ctx))
	require.Empty(t, h.sched.GateReasonCounts())
	calls, _, _ := h.mock.snapshot()
	require.Equal(t, 1, calls)

	// Settle playback completion so scheduler is no longer busy.
	var playbackID string
	var playbackGen uint64
	var lastSeq int64
	for _, it := range h.rec.Session.DrainOutboundOrdered() {
		switch m := it.Message.(type) {
		case voiceproto.PlaybackStartMessage:
			if m.Kind == voiceproto.PlaybackKindProactiveDigest {
				playbackID = m.PlaybackID
				playbackGen = m.Generation
			}
		case voiceproto.PlaybackEndMessage:
			if m.PlaybackID == playbackID {
				lastSeq = m.LastSentSeq
			}
		}
	}
	require.NotEmpty(t, playbackID)
	require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypePlaybackAck,
		Epoch:      h.rec.Session.Epoch(),
		PlaybackID: playbackID,
		Generation: playbackGen,
		Seq:        lastSeq,
		Status:     voiceproto.PlaybackAckCompleted,
	}))
	h.sched.FlushAcks(ctx)

	// Clear the DB-clock rate-budget ledger row so CheckRateBudget passes on
	// the repeat polls and reaches isDigestAlreadyOffered (lease + activity
	// stay within the 15s TTL).
	_, err := h.client.VoiceProactiveRateEvent.Delete().Exec(ctx)
	require.NoError(t, err)

	h.advance(2 * time.Second)
	require.False(t, h.sched.EvaluateAndSpeak(ctx))
	require.Equal(t, map[string]int64{"digest_already_offered": 1}, h.sched.GateReasonCounts())

	h.advance(2 * time.Second)
	require.False(t, h.sched.EvaluateAndSpeak(ctx))
	require.Equal(t, map[string]int64{"digest_already_offered": 2}, h.sched.GateReasonCounts())

	callsAfter, _, _ := h.mock.snapshot()
	require.Equal(t, 1, callsAfter, "suppressed repeat offers must not re-synthesize")
	require.Equal(t, int64(1), h.sched.Metrics().Snapshot().AckOutcomes[ProactiveAckOutcomeCompleted])
	requireNoReasonOrMetricsLeak(t, h, u1.ID, u2.ID)
}

// TestProactiveDigest_MixedBatchAndSingleItemFallbackExactCounts verifies
// exact single-counting across candidate exclusions, subsequent spoken
// candidates, whole-offer refusals, and normal single-item fallback.
func TestProactiveDigest_MixedBatchAndSingleItemFallbackExactCounts(t *testing.T) {
	ctx := context.Background()

	t.Run("normal_single_item_fallback_records_no_gate_reason", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		h.seedUpdate(digestReasonSentinelSummary, h.clock())
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts())
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 1, calls)
	})

	t.Run("mixed_fresh_exclusion_plus_single_item_spoken_counted_once", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		mutedAgent := uuid.NewString()
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.MutedAgentIDs = []string{mutedAgent}
		})

		// Seed one muted fresh pending item and one eligible fresh pending item.
		// BuildDigestPlan sees 2 rows, excludes the muted one, leaves 1 fresh item
		// (!Eligible -> falls back to single-item speech). Muted item must be
		// counted exactly once (not doubled across digest + single-item loops).
		_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        mutedAgent,
			SenderAgentSlug:      "MutedBot",
			ProjectSlug:          "Atlas",
			Category:             store.VoiceProactiveCategoryBlocker,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              digestReasonSentinelSummary,
			DeliveryStatus:       store.VoiceProactiveStatusPending,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)
		eligible := h.seedUpdate("Eligible fresh update", h.clock().Add(10*time.Millisecond))
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{"suppressed": 1}, h.sched.GateReasonCounts())
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 1, calls)
		requireNoReasonOrMetricsLeak(t, h, eligible.ID, mutedAgent)
	})

	t.Run("mixed_fresh_eligible_before_muted_preserves_suppression_count", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		mutedAgent := uuid.NewString()
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.MutedAgentIDs = []string{mutedAgent}
		})

		// Reverse order: eligible item sorts BEFORE the muted sibling
		// (CreatedAt -10ms). Single-item speech returns after speaking the
		// eligible item without visiting the muted sibling; the muted exclusion
		// observed during BuildDigestPlan must still be recorded exactly once.
		eligible := h.seedUpdate("Eligible fresh update first", h.clock().Add(-10*time.Millisecond))
		_, err := h.ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
			OwnerUserID:          h.ownerID,
			SourceKey:            "message:" + uuid.NewString(),
			SourceMessageID:      uuid.NewString(),
			SourceConversationID: uuid.NewString(),
			ProjectID:            h.projectID,
			SenderAgentID:        mutedAgent,
			SenderAgentSlug:      "MutedBot",
			ProjectSlug:          "Atlas",
			Category:             store.VoiceProactiveCategoryBlocker,
			TopicState:           store.VoiceProactiveTopicOpen,
			Summary:              digestReasonSentinelSummary,
			DeliveryStatus:       store.VoiceProactiveStatusPending,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            h.clock(),
			ExpiresAt:            h.clock().Add(24 * time.Hour),
		})
		require.NoError(t, err)
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{"suppressed": 1}, h.sched.GateReasonCounts())
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 1, calls)
		requireNoReasonOrMetricsLeak(t, h, eligible.ID, mutedAgent)
	})

	t.Run("excluded_catch_up_plus_eligible_fresh_preserves_exclusion_and_speaks_fresh", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()

		uCatchUpDenied := seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "cu-denied", digestReasonSentinelSummary)
		uFreshOK := h.seedUpdate("Eligible fresh alongside excluded catch-up", h.clock())

		var deniedAccessCalls atomic.Int32
		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.ID == uCatchUpDenied.ID {
				deniedAccessCalls.Add(1)
				return SourceAccessResult{Allowed: false}, nil
			}
			return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
		}
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{"source_access_denied": 1}, h.sched.GateReasonCounts())
		require.Equal(t, int32(1), deniedAccessCalls.Load(), "excluded catch-up item must not incur extra access reads")
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 1, calls)
		requireNoReasonOrMetricsLeak(t, h, uCatchUpDenied.ID, uFreshOK.ID)
	})

	t.Run("distinct_denied_catch_up_and_fresh_counted_separately", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()

		uOld := seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "old-denied", digestReasonSentinelSummary)
		uFresh := h.seedUpdate("Fresh later denied", h.clock())

		var oldCalls, freshCalls atomic.Int32
		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.ID == uOld.ID {
				oldCalls.Add(1)
				return SourceAccessResult{Allowed: false}, nil
			}
			// Fresh item is allowed during BuildDigestPlan, then denied during single-item fallback.
			if u.ID == uFresh.ID && freshCalls.Add(1) == 1 {
				return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
			}
			return SourceAccessResult{Allowed: false}, nil
		}
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, int32(1), oldCalls.Load(), "catch-up row must not incur extra access reads")
		require.Equal(t, int32(2), freshCalls.Load())
		require.Equal(t, map[string]int64{"source_access_denied": 2}, h.sched.GateReasonCounts())
		requireNoSynthesis(t, h)
		requireNoEmission(t, h)
		requireNoReasonOrMetricsLeak(t, h, uOld.ID, uFresh.ID)
	})

	t.Run("mixed_catch_up_candidate_exclusions_plus_digest_spoken", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		mutedAgent := uuid.NewString()
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.MutedAgentIDs = []string{mutedAgent}
		})

		uMuted := seedDigestCatchUpUpdate(t, h, "", mutedAgent, store.VoiceProactiveCategoryBlocker, "m1", digestReasonSentinelSummary)
		uErr := seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "e1", digestReasonSentinelSummary)
		uOK := seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryCompletion, "ok1", digestReasonSentinelSummary)

		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.ID == uErr.ID {
				return SourceAccessResult{}, errors.New("injected-secret-error")
			}
			return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
		}
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{
			"suppressed":          1,
			"source_access_error": 1,
		}, h.sched.GateReasonCounts())
		require.Zero(t, h.sched.GateReasonCounts()["source_access_denied"])
		require.Zero(t, h.sched.GateReasonCounts()["no_candidates"])
		require.Equal(t, int64(1), h.sched.Metrics().Snapshot().DigestOffers)
		requireNoReasonOrMetricsLeak(t, h, uMuted.ID, uErr.ID, uOK.ID)
	})

	t.Run("whole_offer_refusal_mixed_denied_and_error", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()

		uDenied := seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "d1", digestReasonSentinelSummary)
		uErr := seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "e2", digestReasonSentinelSummary)

		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.ID == uErr.ID {
				return SourceAccessResult{}, errors.New("injected-secret-error")
			}
			return SourceAccessResult{Allowed: false}, nil
		}
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{
			"source_access_denied": 1,
			"source_access_error":  1,
		}, h.sched.GateReasonCounts())
		require.Zero(t, h.sched.GateReasonCounts()["no_candidates"])
		requireNoSynthesis(t, h)
		requireNoEmission(t, h)
		requireNoReasonOrMetricsLeak(t, h, uDenied.ID, uErr.ID)
	})
}

// TestProactiveScheduler_RevalidateFailureNeverCountsAsAlreadyClaimed verifies
// that pre-claim revalidation failures on both digest and single-update paths
// record their true ProactiveGateReason once and never fall through
// recordClaimRefusal as ProactiveRefusalAlreadyClaimed.
func TestProactiveScheduler_RevalidateFailureNeverCountsAsAlreadyClaimed(t *testing.T) {
	ctx := context.Background()

	t.Run("digest_revalidate_source_access_error", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "r1", digestReasonSentinelSummary)
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryCompletion, "r2", digestReasonSentinelSummary)
		h.advance(2 * time.Second)

		var calls atomic.Int32
		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			// First 2 calls are BuildDigestPlan; subsequent calls are revalidate (pre-cue + pre-claim).
			if calls.Add(1) > 2 {
				return SourceAccessResult{}, errors.New("injected-secret-error")
			}
			return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
		}

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{"source_access_error": 1}, h.sched.GateReasonCounts())
		require.Zero(t, h.sched.Metrics().Snapshot().ClaimRefusals[ProactiveRefusalAlreadyClaimed])
		require.Empty(t, h.sched.Metrics().Snapshot().ClaimRefusals)
		requireNoReasonOrMetricsLeak(t, h)
	})

	t.Run("digest_revalidate_source_access_denied", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "r3", digestReasonSentinelSummary)
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryCompletion, "r4", digestReasonSentinelSummary)
		h.advance(2 * time.Second)

		var calls atomic.Int32
		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if calls.Add(1) > 2 {
				return SourceAccessResult{Allowed: false}, nil
			}
			return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
		}

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{"source_access_denied": 1}, h.sched.GateReasonCounts())
		require.Zero(t, h.sched.Metrics().Snapshot().ClaimRefusals[ProactiveRefusalAlreadyClaimed])
		require.Empty(t, h.sched.Metrics().Snapshot().ClaimRefusals)
		requireNoReasonOrMetricsLeak(t, h)
	})

	t.Run("single_update_revalidate_source_access_error", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		h.seedUpdate(digestReasonSentinelSummary, h.clock())
		h.advance(2 * time.Second)

		var calls atomic.Int32
		h.sched.verifyAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			// Call 1 is Gate 7 pre-synthesis; subsequent calls are revalidate.
			if calls.Add(1) > 1 {
				return SourceAccessResult{}, errors.New("injected-secret-error")
			}
			return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
		}

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{"source_access_error": 1}, h.sched.GateReasonCounts())
		require.Zero(t, h.sched.Metrics().Snapshot().ClaimRefusals[ProactiveRefusalAlreadyClaimed])
		require.Empty(t, h.sched.Metrics().Snapshot().ClaimRefusals)
		requireNoReasonOrMetricsLeak(t, h)
	})

	t.Run("single_update_revalidate_device_muted", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		h.seedUpdate(digestReasonSentinelSummary, h.clock())
		h.advance(2 * time.Second)

		mutedOnce := false
		h.sched.verifyAccess = func(callCtx context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if !mutedOnce {
				mutedOnce = true
				perm, err := h.ps.GetDevicePermission(callCtx, h.ownerID, h.installationID)
				require.NoError(t, err)
				perm.Muted = true
				_, err = h.ps.SaveDevicePermission(callCtx, perm, perm.Revision)
				require.NoError(t, err)
			}
			return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
		}

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{"device_muted": 1}, h.sched.GateReasonCounts())
		require.Zero(t, h.sched.Metrics().Snapshot().ClaimRefusals[ProactiveRefusalAlreadyClaimed])
		require.Empty(t, h.sched.Metrics().Snapshot().ClaimRefusals)
		requireNoReasonOrMetricsLeak(t, h)
	})

	t.Run("store_not_claimable_records_neutral_not_claimable_never_already_claimed", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		u := h.seedUpdate(digestReasonSentinelSummary, h.clock())
		h.advance(2 * time.Second)

		// Dismiss the update after pre-synth verification so ClaimForSpeech
		// returns store.ErrVoiceProactiveNotClaimable (which also covers
		// missing row, closed topic, expiry, and revision conflict).
		dismissed := false
		h.sched.verifyAccess = func(callCtx context.Context, _ AuthSnapshot, cand *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if !dismissed {
				dismissed = true
				next, err := ApplyProactiveUpdateAction(u, "dismiss", "", h.clock())
				require.NoError(t, err)
				_, err = h.ps.UpdateItemCAS(callCtx, next, u.Revision)
				require.NoError(t, err)
			}
			return SourceAccessResult{Allowed: true, SenderAgentSlug: cand.SenderAgentSlug, ProjectSlug: cand.ProjectSlug}, nil
		}

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts())
		snap := h.sched.Metrics().Snapshot()
		require.Equal(t, map[ProactiveRefusalReason]int64{
			ProactiveRefusalNotClaimable: 1,
		}, snap.ClaimRefusals)
		require.Zero(t, snap.ClaimRefusals[ProactiveRefusalAlreadyClaimed])
		requireNoReasonOrMetricsLeak(t, h, u.ID)
	})
}

// TestProactiveMetrics_DownstreamSpeechAndAckOutcomes verifies that downstream
// speech failures (synth_failed, verify_rejected) and terminal ack outcomes
// (completed, interrupted + client_interrupted classification) are recorded on
// ProactiveMetrics without polluting ProactiveGateReason or changing delivery.
func TestProactiveMetrics_DownstreamSpeechAndAckOutcomes(t *testing.T) {
	ctx := context.Background()

	t.Run("digest_synth_failed", func(t *testing.T) {
		h := newParityHarness(t, "gemini", true, "")
		h.sched.metrics = NewProactiveMetrics()
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "s1", digestReasonSentinelSummary)
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryCompletion, "s2", digestReasonSentinelSummary)
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts())
		require.Equal(t, map[ProactiveSpeechOutcomeReason]int64{
			ProactiveSpeechOutcomeSynthFailed: 1,
		}, h.sched.Metrics().Snapshot().SpeechOutcomes)
		requireNoReasonOrMetricsLeak(t, h)
	})

	t.Run("digest_verify_rejected", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "completely unrelated hallucinated text")
		h.sched.metrics = NewProactiveMetrics()
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "v1", digestReasonSentinelSummary)
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryCompletion, "v2", digestReasonSentinelSummary)
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts())
		require.Equal(t, map[ProactiveSpeechOutcomeReason]int64{
			ProactiveSpeechOutcomeVerifyRejected: 1,
		}, h.sched.Metrics().Snapshot().SpeechOutcomes)
		requireNoReasonOrMetricsLeak(t, h)
	})

	t.Run("single_update_synth_failed_marks_card_only_and_records_metric", func(t *testing.T) {
		h := newParityHarness(t, "gemini", true, "")
		h.sched.metrics = NewProactiveMetrics()
		u := h.seedUpdate(digestReasonSentinelSummary, h.clock())
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts())
		require.Equal(t, map[ProactiveSpeechOutcomeReason]int64{
			ProactiveSpeechOutcomeSynthFailed: 1,
		}, h.sched.Metrics().Snapshot().SpeechOutcomes)

		saved, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusCardOnly, saved.DeliveryStatus)
		requireNoReasonOrMetricsLeak(t, h, u.ID)
	})

	t.Run("single_update_verify_rejected_marks_card_only_and_records_metric", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "completely unrelated hallucinated text")
		h.sched.metrics = NewProactiveMetrics()
		u := h.seedUpdate(digestReasonSentinelSummary, h.clock())
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts())
		require.Equal(t, map[ProactiveSpeechOutcomeReason]int64{
			ProactiveSpeechOutcomeVerifyRejected: 1,
		}, h.sched.Metrics().Snapshot().SpeechOutcomes)

		saved, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusCardOnly, saved.DeliveryStatus)
		requireNoReasonOrMetricsLeak(t, h, u.ID)
	})

	t.Run("interrupted_ack_records_client_interrupted_and_never_playback_error", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.sched.metrics = NewProactiveMetrics()
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryBlocker, "i1", digestReasonSentinelSummary)
		seedDigestCatchUpUpdate(t, h, "", "", store.VoiceProactiveCategoryCompletion, "i2", digestReasonSentinelSummary)
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))

		var playbackID string
		var playbackGen uint64
		for _, it := range h.rec.Session.DrainOutboundOrdered() {
			if m, ok := it.Message.(voiceproto.PlaybackStartMessage); ok && m.Kind == voiceproto.PlaybackKindProactiveDigest {
				playbackID = m.PlaybackID
				playbackGen = m.Generation
			}
		}
		require.NotEmpty(t, playbackID)

		require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypePlaybackAck,
			Epoch:      h.rec.Session.Epoch(),
			PlaybackID: playbackID,
			Generation: playbackGen,
			Seq:        0,
			Status:     voiceproto.PlaybackAckInterrupted,
		}))
		h.sched.FlushAcks(ctx)

		snap := h.sched.Metrics().Snapshot()
		require.Equal(t, map[ProactiveAckOutcome]int64{
			ProactiveAckOutcomeInterrupted: 1,
		}, snap.AckOutcomes)
		require.Equal(t, int64(1), snap.Interruptions[ProactiveInterruptClientInterrupted])
		require.Zero(t, snap.Interruptions[ProactiveInterruptPlaybackError],
			"interrupted playback.ack must never be inferred as playback_error")
		require.Zero(t, snap.Interruptions[ProactiveInterruptOther])
		requireNoReasonOrMetricsLeak(t, h)
	})
}
