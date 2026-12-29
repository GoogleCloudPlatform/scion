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
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type listUpdatesContractStore struct {
	ProactiveStore
	rows  []*store.VoiceProactiveUpdate
	calls []store.VoiceProactiveUpdateListOptions
}

func (s *listUpdatesContractStore) ListUpdates(_ context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
	s.calls = append(s.calls, opts)
	limit := opts.Limit
	if limit <= 0 || limit > maxUpdatesPageLimit {
		limit = defaultUpdatesPageLimit
	}

	matching := make([]*store.VoiceProactiveUpdate, 0, len(s.rows))
	for _, r := range s.rows {
		if r.OwnerUserID != ownerUserID || r.CursorSeq <= opts.Cursor {
			continue
		}
		if !opts.IncludeArchived {
			switch r.DeliveryStatus {
			case store.VoiceProactiveStatusDismissed,
				store.VoiceProactiveStatusSuperseded,
				store.VoiceProactiveStatusExpired:
				continue
			}
		}
		cp := *r
		matching = append(matching, &cp)
	}
	slices.SortFunc(matching, func(a, b *store.VoiceProactiveUpdate) int {
		switch {
		case a.CursorSeq < b.CursorSeq:
			return -1
		case a.CursorSeq > b.CursorSeq:
			return 1
		default:
			return 0
		}
	})
	if len(matching) > limit {
		matching = matching[:limit]
	}
	return matching, nil
}

type listUpdatesContractDeps struct {
	ProactiveDeps
	store        ProactiveStore
	userID       string
	verifyAccess func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
}

func (d *listUpdatesContractDeps) ExperimentEnabled() bool { return true }
func (d *listUpdatesContractDeps) AdmitUserRequest(_ *http.Request) AdmitResult {
	return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: d.userID}}
}
func (d *listUpdatesContractDeps) Store() ProactiveStore { return d.store }
func (d *listUpdatesContractDeps) VerifyUpdateSourceAccess(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
	return d.verifyAccess(ctx, snap, u)
}

// TestHandleListUpdates_UnreadPendingCountIsPageScoped verifies the API
// contract for GET /api/v1/voice/updates: unread_pending_count counts only
// authorized unread rows on the returned page for both delta responses
// (cursor > 0) and paginated initial responses (cursor == 0), without issuing
// an extra full-scan query.
func TestHandleListUpdates_UnreadPendingCountIsPageScoped(t *testing.T) {
	userID := uuid.NewString()
	projID := uuid.NewString()
	allowedAgent := uuid.NewString()
	revokedAgent := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	seenAt := now.Add(-time.Minute)

	makeRow := func(seq int64, senderID, status string, seen *time.Time) *store.VoiceProactiveUpdate {
		return &store.VoiceProactiveUpdate{
			ID:              uuid.NewString(),
			OwnerUserID:     userID,
			ProjectID:       projID,
			SenderAgentID:   senderID,
			SenderAgentSlug: "agent-a",
			ProjectSlug:     "proj-a",
			Category:        store.VoiceProactiveCategoryBlocker,
			Topic:           "topic",
			TopicRevision:   1,
			TopicState:      store.VoiceProactiveTopicOpen,
			Summary:         "Synthetic update",
			DeliveryStatus:  status,
			SeenAt:          seen,
			CursorSeq:       seq,
			Revision:        1,
			CreatedAt:       now,
			UpdatedAt:       now,
			ExpiresAt:       now.Add(24 * time.Hour),
		}
	}

	verifyAccess := func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
		if u.SenderAgentID == revokedAgent {
			return SourceAccessResult{Allowed: false}, nil
		}
		return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
	}

	doList := func(t *testing.T, handler *ProactiveHTTPHandler, target string) listProactiveUpdatesResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		handler.HandleListUpdates(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var resp listProactiveUpdatesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	t.Run("delta_cursor_gt_zero_reflects_only_returned_delta_page", func(t *testing.T) {
		fakeStore := &listUpdatesContractStore{
			rows: []*store.VoiceProactiveUpdate{
				makeRow(1, allowedAgent, store.VoiceProactiveStatusPending, nil),
				makeRow(2, allowedAgent, store.VoiceProactiveStatusCardOnly, nil),
				makeRow(3, allowedAgent, store.VoiceProactiveStatusCatchUp, nil),
				makeRow(4, allowedAgent, store.VoiceProactiveStatusPending, &seenAt),
				makeRow(5, revokedAgent, store.VoiceProactiveStatusPending, nil),
				makeRow(6, allowedAgent, store.VoiceProactiveStatusPending, nil),
			},
		}
		handler := NewProactiveHTTPHandler(&listUpdatesContractDeps{
			store:        fakeStore,
			userID:       userID,
			verifyAccess: verifyAccess,
		})

		// Delta after cursor=3 sees seq 4 (seen), seq 5 (revoked), seq 6 (unread).
		// Only seq 6 is an authorized unread row on this delta page, even though
		// 3 earlier unread rows exist at cursor_seq 1..3.
		delta := doList(t, handler, "/api/v1/voice/updates?cursor=3&limit=50")
		require.Len(t, delta.Updates, 2)
		require.Equal(t, int64(4), delta.Updates[0].CursorSeq)
		require.Equal(t, int64(6), delta.Updates[1].CursorSeq)
		require.Equal(t, int64(6), delta.NextCursor)
		require.Equal(t, 1, delta.UnreadPendingCount)
		require.Len(t, fakeStore.calls, 1)
		require.Equal(t, int64(3), fakeStore.calls[0].Cursor)

		// Empty delta after cursor=6 reports 0 rather than rescanning earlier unread rows.
		emptyDelta := doList(t, handler, "/api/v1/voice/updates?cursor=6&limit=50")
		require.Empty(t, emptyDelta.Updates)
		require.Equal(t, int64(6), emptyDelta.NextCursor)
		require.Equal(t, 0, emptyDelta.UnreadPendingCount)
		require.Len(t, fakeStore.calls, 2)
		require.Equal(t, int64(6), fakeStore.calls[1].Cursor)
	})

	t.Run("paginated_cursor_zero_reflects_only_returned_page", func(t *testing.T) {
		fakeStore := &listUpdatesContractStore{
			rows: []*store.VoiceProactiveUpdate{
				makeRow(1, allowedAgent, store.VoiceProactiveStatusPending, nil),
				makeRow(2, revokedAgent, store.VoiceProactiveStatusPending, nil),
				makeRow(3, allowedAgent, store.VoiceProactiveStatusCardOnly, nil),
				makeRow(4, allowedAgent, store.VoiceProactiveStatusCatchUp, nil),
				makeRow(5, allowedAgent, store.VoiceProactiveStatusPending, nil),
			},
		}
		handler := NewProactiveHTTPHandler(&listUpdatesContractDeps{
			store:        fakeStore,
			userID:       userID,
			verifyAccess: verifyAccess,
		})

		// First page (cursor=0, limit=3) fetches seq 1..3; seq 2 is unauthorized.
		// unread_pending_count is 2 (seq 1, 3), not 4 across all unseen pages.
		page1 := doList(t, handler, "/api/v1/voice/updates?cursor=0&limit=3")
		require.Len(t, page1.Updates, 2)
		require.Equal(t, int64(1), page1.Updates[0].CursorSeq)
		require.Equal(t, int64(3), page1.Updates[1].CursorSeq)
		require.Equal(t, int64(3), page1.NextCursor)
		require.Equal(t, 2, page1.UnreadPendingCount)
		require.Len(t, fakeStore.calls, 1)
		require.Equal(t, int64(0), fakeStore.calls[0].Cursor)
		require.Equal(t, 3, fakeStore.calls[0].Limit)

		// Second page (cursor=3, limit=3) fetches seq 4..5 and counts only those 2 rows.
		page2 := doList(t, handler, "/api/v1/voice/updates?cursor=3&limit=3")
		require.Len(t, page2.Updates, 2)
		require.Equal(t, int64(4), page2.Updates[0].CursorSeq)
		require.Equal(t, int64(5), page2.Updates[1].CursorSeq)
		require.Equal(t, int64(5), page2.NextCursor)
		require.Equal(t, 2, page2.UnreadPendingCount)
		require.Len(t, fakeStore.calls, 2)
		require.Equal(t, int64(3), fakeStore.calls[1].Cursor)
		require.Equal(t, 3, fakeStore.calls[1].Limit)
	})
}
