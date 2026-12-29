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

package voice

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type redactionContractStore struct {
	ProactiveStore
	rows     []*store.VoiceProactiveUpdate
	casCalls int
}

func (s *redactionContractStore) ListUpdates(_ context.Context, ownerUserID string, _ store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
	out := make([]*store.VoiceProactiveUpdate, 0, len(s.rows))
	for _, r := range s.rows {
		if r.OwnerUserID == ownerUserID {
			// Return the stored pointer directly to verify handlers do not mutate store rows in place.
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *redactionContractStore) GetUpdate(_ context.Context, ownerUserID, updateID string) (*store.VoiceProactiveUpdate, error) {
	for _, r := range s.rows {
		if r.OwnerUserID == ownerUserID && r.ID == updateID {
			cp := *r
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (s *redactionContractStore) UpdateItemCAS(_ context.Context, u *store.VoiceProactiveUpdate, expectedRevision int64) (*store.VoiceProactiveUpdate, error) {
	s.casCalls++
	for i, r := range s.rows {
		if r.OwnerUserID == u.OwnerUserID && r.ID == u.ID {
			if r.Revision != expectedRevision {
				return nil, store.ErrRevisionConflict
			}
			cp := *u
			cp.Revision = expectedRevision + 1
			s.rows[i] = &cp
			// Return the stored pointer directly to verify handlers do not mutate store rows in place.
			return s.rows[i], nil
		}
	}
	return nil, store.ErrNotFound
}

type redactionContractDeps struct {
	ProactiveDeps
	store        ProactiveStore
	userID       string
	wakes        []ProactiveWakeEvent
	verifyAccess func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
}

func (d *redactionContractDeps) ExperimentEnabled() bool          { return true }
func (d *redactionContractDeps) CheckOrigin(_ *http.Request) bool { return true }
func (d *redactionContractDeps) AdmitUserRequest(_ *http.Request) AdmitResult {
	return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: d.userID}}
}
func (d *redactionContractDeps) Store() ProactiveStore { return d.store }
func (d *redactionContractDeps) WithTx(_ context.Context, fn func(store.Store, ProactiveStore) error) error {
	return fn(nil, d.store)
}
func (d *redactionContractDeps) PublishWake(_ context.Context, _ string, evt ProactiveWakeEvent) {
	d.wakes = append(d.wakes, evt)
}
func (d *redactionContractDeps) VerifyUpdateSourceAccess(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
	return d.verifyAccess(ctx, snap, u)
}

type redactionRecallDeps struct {
	Deps
	recallCalls int
	recallFacts recall.Facts
}

func (d *redactionRecallDeps) ReadRecall(_ context.Context, _ AuthSnapshot, _ recall.Query) (recall.Facts, error) {
	d.recallCalls++
	return d.recallFacts, nil
}

func TestCheckAndReadUpdate_SensitiveRedactsSummaryAndSkipsReadRecall(t *testing.T) {
	ctx := context.Background()
	userID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()
	msgID := uuid.NewString()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	const secretSummary = "CANARY_SENSITIVE_TOKEN_ROTATION_SUMMARY"
	const recallCanary = "CANARY_RECALL_QUOTED_DETAIL"
	const fullBodyCanary = "CANARY_FULL_RAW_SOURCE_DM_BODY"

	row := &store.VoiceProactiveUpdate{
		ID:              uuid.NewString(),
		OwnerUserID:     userID,
		SourceMessageID: msgID,
		ProjectID:       projID,
		SenderAgentID:   agentID,
		SenderAgentSlug: "Build",
		ProjectSlug:     "Atlas",
		Category:        store.VoiceProactiveCategoryBlocker,
		Topic:           "release",
		TopicRevision:   1,
		TopicState:      store.VoiceProactiveTopicOpen,
		Summary:         secretSummary,
		DeliveryStatus:  store.VoiceProactiveStatusSpoken,
		Revision:        1,
		CreatedAt:       now,
		UpdatedAt:       now,
		ExpiresAt:       now.Add(24 * time.Hour),
	}
	st := &redactionContractStore{rows: []*store.VoiceProactiveUpdate{row}}

	newRecallDeps := func() *redactionRecallDeps {
		return &redactionRecallDeps{
			recallFacts: recall.Facts{
				Status: recall.StatusOK,
				Facts: []recall.Fact{{
					Kind:       recall.FactReply,
					MessageID:  msgID,
					AgentID:    agentID,
					QuotedText: recallCanary,
				}},
			},
		}
	}

	t.Run("drift_ref_false_to_live_true_scrubs_and_skips_read_recall", func(t *testing.T) {
		recallDeps := newRecallDeps()
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    st,
			Deps:     recallDeps,
			UserID:   userID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: userID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "Build",
					ProjectSlug:        "Atlas",
					Sensitive:          true,
					FullBodyAuthorized: true,
					SourceMessageBody:  fullBodyCanary,
				}, nil
			},
			Clock: func() time.Time { return now },
		})

		ref := voiceproto.ProactiveUpdateRef{
			UpdateID:        row.ID,
			SourceMessageID: msgID,
			SenderAgentID:   agentID,
			Sender:          "Build",
			Project:         "Atlas",
			Sensitive:       false,
		}
		detail, err := triager.CheckAndReadUpdate(ctx, ref)
		require.NoError(t, err)
		require.True(t, detail.Allowed)
		require.True(t, detail.Sensitive)
		require.Empty(t, detail.Summary)
		require.Empty(t, detail.DetailText)
		require.Equal(t, 0, recallDeps.recallCalls)
	})

	t.Run("drift_ref_true_to_live_false_scrubs_and_skips_read_recall", func(t *testing.T) {
		recallDeps := newRecallDeps()
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    st,
			Deps:     recallDeps,
			UserID:   userID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: userID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "Build",
					ProjectSlug:        "Atlas",
					Sensitive:          false,
					FullBodyAuthorized: true,
					SourceMessageBody:  fullBodyCanary,
				}, nil
			},
			Clock: func() time.Time { return now },
		})

		ref := voiceproto.ProactiveUpdateRef{
			UpdateID:        row.ID,
			SourceMessageID: msgID,
			SenderAgentID:   agentID,
			Sender:          "Build",
			Project:         "Atlas",
			Sensitive:       true,
		}
		detail, err := triager.CheckAndReadUpdate(ctx, ref)
		require.NoError(t, err)
		require.True(t, detail.Allowed)
		require.True(t, detail.Sensitive)
		require.Empty(t, detail.Summary)
		require.Empty(t, detail.DetailText)
		require.Equal(t, 0, recallDeps.recallCalls)

		exact, err := triager.ReadExactSource(ctx, ref)
		require.NoError(t, err)
		require.True(t, exact.Allowed)
		require.True(t, exact.Sensitive)
		require.Empty(t, exact.DetailText)
	})

	t.Run("summary_only_check_skips_read_recall_and_enforces_sensitivity", func(t *testing.T) {
		recallDeps := newRecallDeps()
		liveSensitive := false
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    st,
			Deps:     recallDeps,
			UserID:   userID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: userID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{
					Allowed:         true,
					SenderAgentSlug: "Build",
					ProjectSlug:     "Atlas",
					Sensitive:       liveSensitive,
				}, nil
			},
			Clock: func() time.Time { return now },
		})

		ref := voiceproto.ProactiveUpdateRef{
			UpdateID:        row.ID,
			SourceMessageID: msgID,
			SenderAgentID:   agentID,
			Sender:          "Build",
			Project:         "Atlas",
		}
		detail, err := triager.CheckUpdateSummary(ctx, ref)
		require.NoError(t, err)
		require.True(t, detail.Allowed)
		require.False(t, detail.Sensitive)
		require.Equal(t, secretSummary, detail.Summary)
		require.Empty(t, detail.DetailText)
		require.Equal(t, 0, recallDeps.recallCalls, "summary-only digest check must not invoke ReadRecall")

		liveSensitive = true
		sensDetail, err := triager.CheckUpdateSummary(ctx, ref)
		require.NoError(t, err)
		require.True(t, sensDetail.Allowed)
		require.True(t, sensDetail.Sensitive)
		require.Empty(t, sensDetail.Summary)
		require.Empty(t, sensDetail.DetailText)
		require.Equal(t, 0, recallDeps.recallCalls)
	})

	t.Run("non_sensitive_preserves_authorized_explicit_read_recall_while_exact_stays_gated", func(t *testing.T) {
		recallDeps := newRecallDeps()
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    st,
			Deps:     recallDeps,
			UserID:   userID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: userID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "Build",
					ProjectSlug:        "Atlas",
					Sensitive:          false,
					FullBodyAuthorized: false,
					SourceMessageBody:  fullBodyCanary,
				}, nil
			},
			Clock: func() time.Time { return now },
		})

		ref := voiceproto.ProactiveUpdateRef{
			UpdateID:        row.ID,
			SourceMessageID: msgID,
			SenderAgentID:   agentID,
			Sender:          "Build",
			Project:         "Atlas",
		}
		// Explicit user-requested triage detail preserves authorized #12544 ReadRecall access.
		detail, err := triager.CheckAndReadUpdate(ctx, ref)
		require.NoError(t, err)
		require.True(t, detail.Allowed)
		require.False(t, detail.Sensitive)
		require.Equal(t, 1, recallDeps.recallCalls)
		require.Equal(t, recallCanary, detail.DetailText)

		// Separate exact raw-body readback remains gated on FullBodyAuthorized.
		exact, err := triager.ReadExactSource(ctx, ref)
		require.NoError(t, err)
		require.True(t, exact.Allowed)
		require.Empty(t, exact.DetailText)
	})
}

func TestHandleListUpdates_SensitiveScrubsSummaryPreservingWireShape(t *testing.T) {
	userID := uuid.NewString()
	projID := uuid.NewString()
	sensitiveAgent := uuid.NewString()
	normalAgent := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)

	const secretSummary = "CANARY_TOP_SECRET_HTTP_CARD_SUMMARY"
	const normalSummary = "Normal non-sensitive update summary"

	sensitiveRow := &store.VoiceProactiveUpdate{
		ID:              uuid.NewString(),
		OwnerUserID:     userID,
		ProjectID:       projID,
		SenderAgentID:   sensitiveAgent,
		SenderAgentSlug: "sec-agent",
		ProjectSlug:     "atlas",
		Category:        store.VoiceProactiveCategoryBlocker,
		Topic:           "secret-topic",
		TopicRevision:   1,
		TopicState:      store.VoiceProactiveTopicOpen,
		Summary:         secretSummary,
		DeliveryStatus:  store.VoiceProactiveStatusPending,
		CursorSeq:       1,
		Revision:        1,
		CreatedAt:       now,
		UpdatedAt:       now,
		ExpiresAt:       now.Add(24 * time.Hour),
	}
	normalRow := &store.VoiceProactiveUpdate{
		ID:              uuid.NewString(),
		OwnerUserID:     userID,
		ProjectID:       projID,
		SenderAgentID:   normalAgent,
		SenderAgentSlug: "build-agent",
		ProjectSlug:     "atlas",
		Category:        store.VoiceProactiveCategoryCompletion,
		Topic:           "build-topic",
		TopicRevision:   1,
		TopicState:      store.VoiceProactiveTopicOpen,
		Summary:         normalSummary,
		DeliveryStatus:  store.VoiceProactiveStatusPending,
		CursorSeq:       2,
		Revision:        1,
		CreatedAt:       now,
		UpdatedAt:       now,
		ExpiresAt:       now.Add(24 * time.Hour),
	}

	fakeStore := &redactionContractStore{rows: []*store.VoiceProactiveUpdate{sensitiveRow, normalRow}}
	handler := NewProactiveHTTPHandler(&redactionContractDeps{
		store:  fakeStore,
		userID: userID,
		verifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			return SourceAccessResult{
				Allowed:         true,
				SenderAgentSlug: u.SenderAgentSlug,
				ProjectSlug:     u.ProjectSlug,
				Sensitive:       u.SenderAgentID == sensitiveAgent,
			}, nil
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/updates?limit=50", nil)
	rec := httptest.NewRecorder()
	handler.HandleListUpdates(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	rawBody := rec.Body.String()
	require.NotContains(t, rawBody, secretSummary, "sensitive summary must never appear in HTTP list response")
	require.NotContains(t, rawBody, `"sensitive"`, "HTTP list wire shape must not disclose sensitive classification")
	require.Contains(t, rawBody, normalSummary)

	var resp struct {
		Updates []struct {
			ID      string `json:"id"`
			Summary string `json:"summary"`
		} `json:"updates"`
		UnreadPendingCount int `json:"unread_pending_count"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Updates, 2)
	require.Equal(t, 2, resp.UnreadPendingCount)

	require.Equal(t, sensitiveRow.ID, resp.Updates[0].ID)
	require.Empty(t, resp.Updates[0].Summary, "sensitive card summary must be empty")
	require.Equal(t, secretSummary, sensitiveRow.Summary, "redaction must not mutate stored row in place")

	require.Equal(t, normalRow.ID, resp.Updates[1].ID)
	require.Equal(t, normalSummary, resp.Updates[1].Summary)
}

func TestHandleUpdateAction_SensitiveScrubsSummaryPreservingWireShape(t *testing.T) {
	userID := uuid.NewString()
	projID := uuid.NewString()
	sensitiveAgent := uuid.NewString()
	normalAgent := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)

	const secretSummary = "CANARY_TOP_SECRET_ACTION_RESPONSE_SUMMARY"
	const normalSummary = "Normal action response summary"

	for _, tc := range []struct {
		name      string
		action    string
		sensitive bool
		summary   string
		wantWake  string
	}{
		{name: "sensitive_mark_seen", action: "mark_seen", sensitive: true, summary: secretSummary},
		{name: "sensitive_play", action: "play", sensitive: true, summary: secretSummary, wantWake: "play"},
		{name: "non_sensitive_mark_seen", action: "mark_seen", sensitive: false, summary: normalSummary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentID := normalAgent
			if tc.sensitive {
				agentID = sensitiveAgent
			}
			row := &store.VoiceProactiveUpdate{
				ID:              uuid.NewString(),
				OwnerUserID:     userID,
				ProjectID:       projID,
				SenderAgentID:   agentID,
				SenderAgentSlug: "sec-agent",
				ProjectSlug:     "atlas",
				Category:        store.VoiceProactiveCategoryBlocker,
				Topic:           "topic",
				TopicRevision:   1,
				TopicState:      store.VoiceProactiveTopicOpen,
				Summary:         tc.summary,
				DeliveryStatus:  store.VoiceProactiveStatusCardOnly,
				CursorSeq:       1,
				Revision:        1,
				CreatedAt:       now,
				UpdatedAt:       now,
				ExpiresAt:       now.Add(24 * time.Hour),
			}

			fakeStore := &redactionContractStore{rows: []*store.VoiceProactiveUpdate{row}}
			deps := &redactionContractDeps{
				store:  fakeStore,
				userID: userID,
				verifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
					return SourceAccessResult{
						Allowed:         true,
						SenderAgentSlug: u.SenderAgentSlug,
						ProjectSlug:     u.ProjectSlug,
						Sensitive:       tc.sensitive,
					}, nil
				},
			}
			handler := NewProactiveHTTPHandler(deps)

			body := `{"action":"` + tc.action + `","expected_revision":1}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/updates/"+row.ID+"/action", strings.NewReader(body))
			req.SetPathValue("id", row.ID)
			rec := httptest.NewRecorder()
			handler.HandleUpdateAction(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			rawBody := rec.Body.String()
			require.NotContains(t, rawBody, `"sensitive"`, "HTTP action wire shape must not disclose sensitive classification")

			var resp struct {
				Update struct {
					ID       string `json:"id"`
					Summary  string `json:"summary"`
					Revision int64  `json:"revision"`
				} `json:"update"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, row.ID, resp.Update.ID)
			require.Equal(t, int64(2), resp.Update.Revision)

			if tc.sensitive {
				require.NotContains(t, rawBody, secretSummary, "sensitive summary must never appear in HTTP action response")
				require.Empty(t, resp.Update.Summary)
				require.Equal(t, secretSummary, fakeStore.rows[0].Summary, "redaction must not mutate stored row in place")
			} else {
				require.Equal(t, normalSummary, resp.Update.Summary)
			}
			if tc.wantWake != "" {
				require.Len(t, deps.wakes, 1)
				require.Equal(t, tc.wantWake, deps.wakes[0].Action)
			}
		})
	}
}

func TestHandleUpdateAction_PostCommitTOCTOUDrift(t *testing.T) {
	userID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)

	const secretSummary = "CANARY_POST_COMMIT_DRIFT_SUMMARY"
	const normalSummary = "Stable non-sensitive action summary"

	for _, tc := range []struct {
		name         string
		action       string
		summary      string
		pre          SourceAccessResult
		post         SourceAccessResult
		postErr      error
		wantRedacted bool
		wantWake     string
	}{
		{
			name:         "mark_seen_flips_sensitive_during_cas",
			action:       "mark_seen",
			summary:      secretSummary,
			pre:          SourceAccessResult{Allowed: true, SenderAgentSlug: "sec-agent", ProjectSlug: "atlas", Sensitive: false},
			post:         SourceAccessResult{Allowed: true, SenderAgentSlug: "sec-agent", ProjectSlug: "atlas", Sensitive: true},
			wantRedacted: true,
		},
		{
			name:         "play_flips_sensitive_during_cas",
			action:       "play",
			summary:      secretSummary,
			pre:          SourceAccessResult{Allowed: true, SenderAgentSlug: "sec-agent", ProjectSlug: "atlas", Sensitive: false},
			post:         SourceAccessResult{Allowed: true, SenderAgentSlug: "sec-agent", ProjectSlug: "atlas", Sensitive: true},
			wantRedacted: true,
			wantWake:     "play",
		},
		{
			name:         "prior_sensitive_honored_when_post_clears",
			action:       "mark_seen",
			summary:      secretSummary,
			pre:          SourceAccessResult{Allowed: true, SenderAgentSlug: "sec-agent", ProjectSlug: "atlas", Sensitive: true},
			post:         SourceAccessResult{Allowed: true, SenderAgentSlug: "sec-agent", ProjectSlug: "atlas", Sensitive: false},
			wantRedacted: true,
		},
		{
			name:         "revoked_during_cas_withholds_summary_without_repeating_action",
			action:       "mark_seen",
			summary:      secretSummary,
			pre:          SourceAccessResult{Allowed: true, SenderAgentSlug: "sec-agent", ProjectSlug: "atlas", Sensitive: false},
			post:         SourceAccessResult{Allowed: false},
			wantRedacted: true,
		},
		{
			name:         "verify_error_during_cas_withholds_summary_without_repeating_action",
			action:       "mark_seen",
			summary:      secretSummary,
			pre:          SourceAccessResult{Allowed: true, SenderAgentSlug: "sec-agent", ProjectSlug: "atlas", Sensitive: false},
			postErr:      errors.New("transient access check error"),
			wantRedacted: true,
		},
		{
			name:         "stable_non_sensitive_preserves_summary",
			action:       "mark_seen",
			summary:      normalSummary,
			pre:          SourceAccessResult{Allowed: true, SenderAgentSlug: "build-agent", ProjectSlug: "atlas", Sensitive: false},
			post:         SourceAccessResult{Allowed: true, SenderAgentSlug: "build-agent", ProjectSlug: "atlas", Sensitive: false},
			wantRedacted: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := &store.VoiceProactiveUpdate{
				ID:              uuid.NewString(),
				OwnerUserID:     userID,
				ProjectID:       projID,
				SenderAgentID:   agentID,
				SenderAgentSlug: "sec-agent",
				ProjectSlug:     "atlas",
				Category:        store.VoiceProactiveCategoryBlocker,
				Topic:           "topic",
				TopicRevision:   1,
				TopicState:      store.VoiceProactiveTopicOpen,
				Summary:         tc.summary,
				DeliveryStatus:  store.VoiceProactiveStatusCardOnly,
				CursorSeq:       1,
				Revision:        1,
				CreatedAt:       now,
				UpdatedAt:       now,
				ExpiresAt:       now.Add(24 * time.Hour),
			}

			fakeStore := &redactionContractStore{rows: []*store.VoiceProactiveUpdate{row}}
			verifyCalls := 0
			deps := &redactionContractDeps{
				store:  fakeStore,
				userID: userID,
				verifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
					verifyCalls++
					if fakeStore.rows[0].Revision >= 2 {
						return tc.post, tc.postErr
					}
					return tc.pre, nil
				},
			}
			handler := NewProactiveHTTPHandler(deps)

			body := `{"action":"` + tc.action + `","expected_revision":1}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/updates/"+row.ID+"/action", strings.NewReader(body))
			req.SetPathValue("id", row.ID)
			rec := httptest.NewRecorder()
			handler.HandleUpdateAction(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, 1, fakeStore.casCalls, "committed CAS action must execute exactly once")
			require.Equal(t, 2, verifyCalls, "must verify access before CAS and re-verify before response")

			rawBody := rec.Body.String()
			require.NotContains(t, rawBody, `"sensitive"`)

			var resp struct {
				Update struct {
					ID       string `json:"id"`
					Summary  string `json:"summary"`
					Revision int64  `json:"revision"`
				} `json:"update"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, row.ID, resp.Update.ID)
			require.Equal(t, int64(2), resp.Update.Revision)

			if tc.wantRedacted {
				require.NotContains(t, rawBody, secretSummary, "withheld summary must never appear in HTTP action response")
				require.Empty(t, resp.Update.Summary)
				require.Equal(t, secretSummary, fakeStore.rows[0].Summary, "redaction must not mutate stored row in place")
			} else {
				require.Equal(t, normalSummary, resp.Update.Summary)
			}
			if tc.wantWake != "" {
				require.Len(t, deps.wakes, 1)
				require.Equal(t, tc.wantWake, deps.wakes[0].Action)
			}
		})
	}
}

func TestCheckAndReadUpdate_PostRecallTOCTOUDrift(t *testing.T) {
	ctx := context.Background()
	userID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()
	msgID := uuid.NewString()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	const secretSummary = "CANARY_POST_RECALL_SUMMARY"
	const recallCanary = "CANARY_POST_RECALL_QUOTED_DETAIL"

	row := &store.VoiceProactiveUpdate{
		ID:              uuid.NewString(),
		OwnerUserID:     userID,
		SourceMessageID: msgID,
		ProjectID:       projID,
		SenderAgentID:   agentID,
		SenderAgentSlug: "Build",
		ProjectSlug:     "Atlas",
		Category:        store.VoiceProactiveCategoryBlocker,
		Topic:           "release",
		TopicRevision:   1,
		TopicState:      store.VoiceProactiveTopicOpen,
		Summary:         secretSummary,
		DeliveryStatus:  store.VoiceProactiveStatusSpoken,
		Revision:        1,
		CreatedAt:       now,
		UpdatedAt:       now,
		ExpiresAt:       now.Add(24 * time.Hour),
	}
	st := &redactionContractStore{rows: []*store.VoiceProactiveUpdate{row}}
	ref := voiceproto.ProactiveUpdateRef{
		UpdateID:        row.ID,
		SourceMessageID: msgID,
		SenderAgentID:   agentID,
		Sender:          "Build",
		Project:         "Atlas",
		Sensitive:       false,
	}

	newRecallDeps := func() *redactionRecallDeps {
		return &redactionRecallDeps{
			recallFacts: recall.Facts{
				Status: recall.StatusOK,
				Facts: []recall.Fact{{
					Kind:       recall.FactReply,
					MessageID:  msgID,
					AgentID:    agentID,
					QuotedText: recallCanary,
				}},
			},
		}
	}

	t.Run("sensitive_flip_during_recall_drops_quoted_and_cached_preview", func(t *testing.T) {
		recallDeps := newRecallDeps()
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    st,
			Deps:     recallDeps,
			UserID:   userID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: userID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{
					Allowed:         true,
					SenderAgentSlug: "Build",
					ProjectSlug:     "Atlas",
					Sensitive:       recallDeps.recallCalls > 0,
				}, nil
			},
			Clock: func() time.Time { return now },
		})

		detail, err := triager.CheckAndReadUpdate(ctx, ref)
		require.NoError(t, err)
		require.True(t, detail.Allowed)
		require.True(t, detail.Sensitive)
		require.Empty(t, detail.Summary)
		require.Empty(t, detail.DetailText)
		require.Equal(t, 1, recallDeps.recallCalls)
	})

	t.Run("revoked_during_recall_fails_closed", func(t *testing.T) {
		recallDeps := newRecallDeps()
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    st,
			Deps:     recallDeps,
			UserID:   userID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: userID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				if recallDeps.recallCalls > 0 {
					return SourceAccessResult{Allowed: false}, nil
				}
				return SourceAccessResult{Allowed: true, SenderAgentSlug: "Build", ProjectSlug: "Atlas"}, nil
			},
			Clock: func() time.Time { return now },
		})

		detail, err := triager.CheckAndReadUpdate(ctx, ref)
		require.NoError(t, err)
		require.False(t, detail.Allowed)
		require.Empty(t, detail.Summary)
		require.Empty(t, detail.DetailText)
		require.Equal(t, 1, recallDeps.recallCalls)
	})

	t.Run("verify_error_during_recall_fails_closed", func(t *testing.T) {
		recallDeps := newRecallDeps()
		verifyErr := errors.New("post-recall verify failed")
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    st,
			Deps:     recallDeps,
			UserID:   userID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: userID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				if recallDeps.recallCalls > 0 {
					return SourceAccessResult{}, verifyErr
				}
				return SourceAccessResult{Allowed: true, SenderAgentSlug: "Build", ProjectSlug: "Atlas"}, nil
			},
			Clock: func() time.Time { return now },
		})

		detail, err := triager.CheckAndReadUpdate(ctx, ref)
		require.ErrorIs(t, err, verifyErr)
		require.False(t, detail.Allowed)
		require.Empty(t, detail.Summary)
		require.Empty(t, detail.DetailText)
		require.Equal(t, 1, recallDeps.recallCalls)
	})
}
