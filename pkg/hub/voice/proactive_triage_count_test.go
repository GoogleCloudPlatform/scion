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
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// fakeCountProactiveStore embeds ProactiveStore and implements only
// ListUpdates with the same cursor_seq ASC + IncludeArchived contract as
// entadapter.VoiceProactiveStore, plus optional fault/page hooks for unit tests.
type fakeCountProactiveStore struct {
	ProactiveStore
	mu     sync.Mutex
	rows   []*store.VoiceProactiveUpdate
	listFn func(ctx context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error)
}

func (f *fakeCountProactiveStore) ListUpdates(ctx context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
	if f.listFn != nil {
		return f.listFn(ctx, ownerUserID, opts)
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	limit := opts.Limit
	if limit <= 0 || limit > maxUpdatesPageLimit {
		limit = defaultUpdatesPageLimit
	}

	var matched []*store.VoiceProactiveUpdate
	for _, r := range f.rows {
		if r.OwnerUserID != ownerUserID || r.CursorSeq <= opts.Cursor {
			continue
		}
		if !opts.IncludeArchived &&
			(r.DeliveryStatus == store.VoiceProactiveStatusDismissed ||
				r.DeliveryStatus == store.VoiceProactiveStatusSuperseded ||
				r.DeliveryStatus == store.VoiceProactiveStatusExpired) {
			continue
		}
		cp := *r
		matched = append(matched, &cp)
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].CursorSeq < matched[j].CursorSeq
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, nil
}

func makeCountTestUpdate(ownerID, id, msgID, senderID, senderSlug, status string, seq int64, now time.Time) *store.VoiceProactiveUpdate {
	return &store.VoiceProactiveUpdate{
		ID:                   id,
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + msgID,
		SourceMessageID:      msgID,
		SourceConversationID: "conv-1",
		ProjectID:            "proj-1",
		SenderAgentID:        senderID,
		SenderAgentSlug:      senderSlug,
		ProjectSlug:          "Atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		Topic:                "topic-" + id,
		TopicRevision:        1,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              "Synthetic summary " + id,
		DeliveryStatus:       status,
		AttemptState:         store.VoiceProactiveAttemptNone,
		CursorSeq:            seq,
		Revision:             1,
		CreatedAt:            now,
		UpdatedAt:            now,
		ExpiresAt:            now.Add(24 * time.Hour),
	}
}

func TestHubProactiveTriager_CountUnreadUpdates_SameSenderCountsTwiceAndDedupesByIdentity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 30, 0, 0, time.UTC)
	ownerID := "user-1"

	// Two distinct unread cards from the exact same sender MUST count twice.
	u1 := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-b", "BuildB", store.VoiceProactiveStatusCatchUp, 1, now)
	u2 := makeCountTestUpdate(ownerID, "upd-2", "msg-2", "agent-b", "BuildB", store.VoiceProactiveStatusCardOnly, 2, now)
	// Duplicate SourceMessageID under a different UpdateID MUST be deduped.
	uDupMsg := makeCountTestUpdate(ownerID, "upd-3", "msg-2", "agent-b", "BuildB", store.VoiceProactiveStatusPending, 3, now)

	ps := &fakeCountProactiveStore{rows: []*store.VoiceProactiveUpdate{u1, u2, uDupMsg}}
	triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
		Store:  ps,
		UserID: ownerID,
		Snapshot: func() AuthSnapshot {
			return AuthSnapshot{UserID: ownerID}
		},
		VerifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
		},
		Clock: func() time.Time { return now },
	})

	count, complete, err := triager.CountUnreadUpdates(ctx)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, 2, count, "two distinct cards from the same sender must count twice; duplicate SourceMessageID must dedupe")

	// Also verify UpdateID dedup when the same row reappears across pages due to
	// concurrent cursor_seq movement.
	var pageCalls int
	dupAcrossPages := &fakeCountProactiveStore{
		listFn: func(_ context.Context, _ string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
			pageCalls++
			if opts.Cursor == 0 {
				return []*store.VoiceProactiveUpdate{u1, u2}, nil
			}
			// Simulate u1 moving forward in cursor_seq and appearing on page 2.
			u1Moved := *u1
			u1Moved.CursorSeq = 10
			return []*store.VoiceProactiveUpdate{&u1Moved}, nil
		},
	}
	triagerDup := NewHubProactiveTriager(HubProactiveTriagerConfig{
		Store:          dupAcrossPages,
		UserID:         ownerID,
		CountPageLimit: 2,
		CountMaxPages:  5,
		Snapshot:       func() AuthSnapshot { return AuthSnapshot{UserID: ownerID} },
		VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			return SourceAccessResult{Allowed: true}, nil
		},
		Clock: func() time.Time { return now },
	})

	count, complete, err = triagerDup.CountUnreadUpdates(ctx)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, 2, count)
	require.Equal(t, 2, pageCalls)
}

func TestHubProactiveTriager_CountUnreadUpdates_BadgeDefinitionFiltering(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 30, 0, 0, time.UTC)
	ownerID := "user-1"
	seenAt := now.Add(-5 * time.Minute)
	snoozeUntil := now.Add(time.Hour)

	// Eligible unread statuses (3 total): pending, card_only, catch_up with SeenAt == nil.
	uPending := makeCountTestUpdate(ownerID, "upd-pending", "msg-pending", "agent-1", "A", store.VoiceProactiveStatusPending, 1, now)
	uCardOnly := makeCountTestUpdate(ownerID, "upd-card", "msg-card", "agent-1", "A", store.VoiceProactiveStatusCardOnly, 2, now)
	uCatchUp := makeCountTestUpdate(ownerID, "upd-catchup", "msg-catchup", "agent-2", "B", store.VoiceProactiveStatusCatchUp, 3, now)

	// Seen items (must be excluded).
	uSeenPending := makeCountTestUpdate(ownerID, "upd-seen-pending", "msg-seen-1", "agent-1", "A", store.VoiceProactiveStatusPending, 4, now)
	uSeenPending.SeenAt = &seenAt
	uSeenCard := makeCountTestUpdate(ownerID, "upd-seen-card", "msg-seen-2", "agent-1", "A", store.VoiceProactiveStatusCardOnly, 5, now)
	uSeenCard.SeenAt = &seenAt

	// Snoozed items (must be excluded to match badge).
	uSnoozed1h := makeCountTestUpdate(ownerID, "upd-snoozed-1h", "msg-snoozed-1", "agent-1", "A", store.VoiceProactiveStatusSnoozed, 6, now)
	uSnoozed1h.SnoozeUntil = &snoozeUntil
	uSnoozedNext := makeCountTestUpdate(ownerID, "upd-snoozed-next", "msg-snoozed-2", "agent-1", "A", store.VoiceProactiveStatusSnoozed, 7, now)
	uSnoozedNext.SnoozeNextSession = true

	// Non-unread active/terminal delivery statuses (must be excluded).
	uSpoken := makeCountTestUpdate(ownerID, "upd-spoken", "msg-spoken", "agent-1", "A", store.VoiceProactiveStatusSpoken, 8, now)
	uInterrupted := makeCountTestUpdate(ownerID, "upd-interrupted", "msg-interrupted", "agent-1", "A", store.VoiceProactiveStatusInterrupted, 9, now)
	uClaiming := makeCountTestUpdate(ownerID, "upd-claiming", "msg-claiming", "agent-1", "A", store.VoiceProactiveStatusClaiming, 10, now)
	uDismissed := makeCountTestUpdate(ownerID, "upd-dismissed", "msg-dismissed", "agent-1", "A", store.VoiceProactiveStatusDismissed, 11, now)
	uResolvedStatus := makeCountTestUpdate(ownerID, "upd-resolved-st", "msg-resolved-st", "agent-1", "A", store.VoiceProactiveStatusResolved, 12, now)
	uSupersededStatus := makeCountTestUpdate(ownerID, "upd-superseded-st", "msg-superseded-st", "agent-1", "A", store.VoiceProactiveStatusSuperseded, 13, now)

	// Stale closed-topic row even if delivery_status was not yet updated.
	uStaleTopic := makeCountTestUpdate(ownerID, "upd-stale-topic", "msg-stale-topic", "agent-1", "A", store.VoiceProactiveStatusPending, 14, now)
	uStaleTopic.TopicState = store.VoiceProactiveTopicResolved

	// Expired row (ExpiresAt in the past, even if delivery_status is still pending).
	uExpired := makeCountTestUpdate(ownerID, "upd-expired", "msg-expired", "agent-1", "A", store.VoiceProactiveStatusPending, 15, now)
	uExpired.ExpiresAt = now.Add(-time.Second)

	// Revoked source access row (must be excluded).
	uRevoked := makeCountTestUpdate(ownerID, "upd-revoked", "msg-revoked", "agent-revoked", "Revoked", store.VoiceProactiveStatusPending, 16, now)

	ps := &fakeCountProactiveStore{
		rows: []*store.VoiceProactiveUpdate{
			uPending, uCardOnly, uCatchUp,
			uSeenPending, uSeenCard,
			uSnoozed1h, uSnoozedNext,
			uSpoken, uInterrupted, uClaiming, uDismissed, uResolvedStatus, uSupersededStatus,
			uStaleTopic, uExpired, uRevoked,
		},
	}

	triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
		Store:  ps,
		UserID: ownerID,
		Snapshot: func() AuthSnapshot {
			return AuthSnapshot{UserID: ownerID}
		},
		VerifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			if u.SenderAgentID == "agent-revoked" {
				return SourceAccessResult{Allowed: false}, nil
			}
			return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
		},
		Clock: func() time.Time { return now },
	})

	count, complete, err := triager.CountUnreadUpdates(ctx)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, 3, count)
}

func TestHubProactiveTriager_CountUnreadUpdates_PagingCompleteAndIncomplete(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 30, 0, 0, time.UTC)
	ownerID := "user-1"

	var rows []*store.VoiceProactiveUpdate
	for i := 1; i <= 5; i++ {
		rows = append(rows, makeCountTestUpdate(
			ownerID,
			fmt.Sprintf("upd-%d", i),
			fmt.Sprintf("msg-%d", i),
			"agent-1", "Build",
			store.VoiceProactiveStatusCatchUp,
			int64(i),
			now,
		))
	}
	ps := &fakeCountProactiveStore{rows: rows}

	t.Run("multi-page complete traversal", func(t *testing.T) {
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          ps,
			UserID:         ownerID,
			CountPageLimit: 2,
			CountMaxPages:  5,
			Snapshot:       func() AuthSnapshot { return AuthSnapshot{UserID: ownerID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.NoError(t, err)
		require.True(t, complete)
		require.Equal(t, 5, count)
	})

	t.Run("exact multiple of pageLimit completes cleanly when cap allows empty final page", func(t *testing.T) {
		ps4 := &fakeCountProactiveStore{rows: rows[:4]}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          ps4,
			UserID:         ownerID,
			CountPageLimit: 2,
			CountMaxPages:  3, // page 1 (2), page 2 (2), page 3 (0) -> complete
			Snapshot:       func() AuthSnapshot { return AuthSnapshot{UserID: ownerID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.NoError(t, err)
		require.True(t, complete)
		require.Equal(t, 4, count)
	})

	t.Run("capped paging reports incomplete instead of falsely claiming exact count", func(t *testing.T) {
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          ps,
			UserID:         ownerID,
			CountPageLimit: 2,
			CountMaxPages:  2, // reads 4 of 5 rows, hits cap with full page
			Snapshot:       func() AuthSnapshot { return AuthSnapshot{UserID: ownerID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.NoError(t, err)
		require.False(t, complete, "capped paging must report complete=false so callers never state an exact count")
		require.Equal(t, 4, count)
	})

	t.Run("capped paging with 0 unread in scanned pages still reports incomplete (never infers 0)", func(t *testing.T) {
		seenAt := now.Add(-time.Minute)
		var seenRows []*store.VoiceProactiveUpdate
		for i := 1; i <= 4; i++ {
			r := makeCountTestUpdate(ownerID, fmt.Sprintf("seen-%d", i), fmt.Sprintf("msg-s-%d", i), "agent-1", "Build", store.VoiceProactiveStatusPending, int64(i), now)
			r.SeenAt = &seenAt
			seenRows = append(seenRows, r)
		}
		// Unread item lives on page 3 past the 2-page cap.
		seenRows = append(seenRows, makeCountTestUpdate(ownerID, "unread-5", "msg-u-5", "agent-1", "Build", store.VoiceProactiveStatusPending, 5, now))

		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          &fakeCountProactiveStore{rows: seenRows},
			UserID:         ownerID,
			CountPageLimit: 2,
			CountMaxPages:  2,
			Snapshot:       func() AuthSnapshot { return AuthSnapshot{UserID: ownerID} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.NoError(t, err)
		require.False(t, complete, "incomplete paging must never return (0, true, nil)")
		require.Equal(t, 0, count)
	})
}

func TestHubProactiveTriager_CountUnreadUpdates_LookupFailuresNeverInferZero(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 30, 0, 0, time.UTC)
	ownerID := "user-1"
	sentinelErr := errors.New("store lookup failed")

	t.Run("nil triager or missing store", func(t *testing.T) {
		var nilTriager *HubProactiveTriager
		count, complete, err := nilTriager.CountUnreadUpdates(ctx)
		require.Error(t, err)
		require.False(t, complete)
		require.Zero(t, count)

		noStore := NewHubProactiveTriager(HubProactiveTriagerConfig{UserID: ownerID})
		count, complete, err = noStore.CountUnreadUpdates(ctx)
		require.Error(t, err)
		require.False(t, complete)
		require.Zero(t, count)
	})

	t.Run("ListUpdates error on first page", func(t *testing.T) {
		ps := &fakeCountProactiveStore{
			listFn: func(_ context.Context, _ string, _ store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
				return nil, sentinelErr
			},
		}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:  ps,
			UserID: ownerID,
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})
		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.ErrorIs(t, err, sentinelErr)
		require.False(t, complete)
		require.Zero(t, count)
	})

	t.Run("ListUpdates error on second page fails closed", func(t *testing.T) {
		u1 := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-1", "A", store.VoiceProactiveStatusPending, 1, now)
		u2 := makeCountTestUpdate(ownerID, "upd-2", "msg-2", "agent-1", "A", store.VoiceProactiveStatusPending, 2, now)
		ps := &fakeCountProactiveStore{
			listFn: func(_ context.Context, _ string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
				if opts.Cursor == 0 {
					return []*store.VoiceProactiveUpdate{u1, u2}, nil
				}
				return nil, sentinelErr
			},
		}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          ps,
			UserID:         ownerID,
			CountPageLimit: 2,
			CountMaxPages:  5,
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})
		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.ErrorIs(t, err, sentinelErr)
		require.False(t, complete)
		require.Zero(t, count)
	})

	t.Run("VerifyAccess lookup error fails closed", func(t *testing.T) {
		u1 := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-1", "A", store.VoiceProactiveStatusPending, 1, now)
		u2 := makeCountTestUpdate(ownerID, "upd-2", "msg-2", "agent-2", "B", store.VoiceProactiveStatusPending, 2, now)
		ps := &fakeCountProactiveStore{rows: []*store.VoiceProactiveUpdate{u1, u2}}
		accessErr := errors.New("authz backend unavailable")

		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:  ps,
			UserID: ownerID,
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				if u.ID == "upd-2" {
					return SourceAccessResult{}, accessErr
				}
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})
		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.ErrorIs(t, err, accessErr)
		require.False(t, complete)
		require.Zero(t, count)
	})

	t.Run("stalled cursor on full page returns error instead of looping", func(t *testing.T) {
		u1 := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-1", "A", store.VoiceProactiveStatusPending, 0, now)
		u2 := makeCountTestUpdate(ownerID, "upd-2", "msg-2", "agent-1", "A", store.VoiceProactiveStatusPending, 0, now)
		ps := &fakeCountProactiveStore{
			listFn: func(_ context.Context, _ string, _ store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
				return []*store.VoiceProactiveUpdate{u1, u2}, nil
			},
		}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          ps,
			UserID:         ownerID,
			CountPageLimit: 2,
			CountMaxPages:  5,
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})
		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.Error(t, err)
		require.False(t, complete)
		require.Zero(t, count)
	})

	t.Run("canceled context returns error", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		ps := &fakeCountProactiveStore{}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:  ps,
			UserID: ownerID,
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})
		count, complete, err := triager.CountUnreadUpdates(cctx)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, complete)
		require.Zero(t, count)
	})
}

func TestHubProactiveTriager_CountUnreadUpdates_RevalidatesAfterUnlock(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 30, 0, 0, time.UTC)
	ownerID := "user-1"

	u1 := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-a", "BuildA", store.VoiceProactiveStatusCatchUp, 1, now)
	u2 := makeCountTestUpdate(ownerID, "upd-2", "msg-2", "agent-b", "BuildB", store.VoiceProactiveStatusCardOnly, 2, now)
	ps := &fakeCountProactiveStore{rows: []*store.VoiceProactiveUpdate{u1, u2}}

	// Bind triager to a live SessionRecord AuthSnapshot (matching handler.go wiring).
	rec := &SessionRecord{
		OwnerUserID: ownerID,
		authSnap:    newAuthSnapshotBox(AuthSnapshot{UserID: ownerID, Identity: "locked"}),
	}

	var verifyCalls atomic.Int64
	triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
		Store:    ps,
		UserID:   ownerID,
		Snapshot: rec.CurrentAuthSnapshot,
		VerifyAccess: func(_ context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			verifyCalls.Add(1)
			switch snap.Identity {
			case "unlocked-all":
				return SourceAccessResult{Allowed: true, SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
			case "unlocked-only-a":
				return SourceAccessResult{Allowed: u.SenderAgentID == "agent-a", SenderAgentSlug: u.SenderAgentSlug, ProjectSlug: u.ProjectSlug}, nil
			default:
				return SourceAccessResult{Allowed: false}, nil
			}
		},
		Clock: func() time.Time { return now },
	})

	// 1. Before unlock: locked snapshot sees 0 authorized unread updates.
	count, complete, err := triager.CountUnreadUpdates(ctx)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, 0, count)

	// 2. Unlock updates the live AuthSnapshot -> same triager instance must
	// revalidate live without returning a stale cached 0.
	rec.SetAuthSnapshot(AuthSnapshot{UserID: ownerID, Identity: "unlocked-all"})
	count, complete, err = triager.CountUnreadUpdates(ctx)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, 2, count)

	// 3. Subsequent visibility change after unlock (agent-b revoked) -> same
	// triager instance must revalidate live and drop count from 2 to 1.
	rec.SetAuthSnapshot(AuthSnapshot{UserID: ownerID, Identity: "unlocked-only-a"})
	count, complete, err = triager.CountUnreadUpdates(ctx)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, 1, count)
	require.GreaterOrEqual(t, verifyCalls.Load(), int64(6), "every call must re-run VerifyAccess live")

	// 4. Concurrent reads + snapshot swaps under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if (idx+j)%2 == 0 {
					rec.SetAuthSnapshot(AuthSnapshot{UserID: ownerID, Identity: "unlocked-all"})
				} else {
					rec.SetAuthSnapshot(AuthSnapshot{UserID: ownerID, Identity: "unlocked-only-a"})
				}
				c, ok, rErr := triager.CountUnreadUpdates(ctx)
				require.NoError(t, rErr)
				if ok {
					require.Contains(t, []int{1, 2}, c)
				} else {
					require.Zero(t, c, "mid-verification snapshot transition must expose no count")
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestHubProactiveTriager_CountUnreadUpdates_CrossPageReconciliationAndAuthHardening(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 0, 35, 0, 0, time.UTC)
	ownerID := "owner-1"

	t.Run("cross-page higher revision marked seen supersedes page 1 unread row", func(t *testing.T) {
		row := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-1", "Build", store.VoiceProactiveStatusCardOnly, 1, now)
		ps := &fakeCountProactiveStore{
			listFn: func(_ context.Context, _ string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
				if opts.Cursor == 0 {
					return []*store.VoiceProactiveUpdate{row}, nil
				}
				if opts.Cursor == 1 {
					newer := *row
					newer.Revision++
					newer.CursorSeq++
					newer.SeenAt = &now
					return []*store.VoiceProactiveUpdate{&newer}, nil
				}
				return nil, nil
			},
		}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          ps,
			UserID:         ownerID,
			CountPageLimit: 1,
			Snapshot:       func() AuthSnapshot { return AuthSnapshot{UserID: ownerID, Identity: "allowed"} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.NoError(t, err)
		require.True(t, complete)
		require.Equal(t, 0, count)
	})

	t.Run("cross-page higher revision denied by VerifyAccess supersedes page 1 row", func(t *testing.T) {
		row := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-1", "Build", store.VoiceProactiveStatusCardOnly, 1, now)
		ps := &fakeCountProactiveStore{
			listFn: func(_ context.Context, _ string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
				if opts.Cursor == 0 {
					return []*store.VoiceProactiveUpdate{row}, nil
				}
				if opts.Cursor == 1 {
					newer := *row
					newer.Revision++
					newer.CursorSeq++
					return []*store.VoiceProactiveUpdate{&newer}, nil
				}
				return nil, nil
			},
		}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          ps,
			UserID:         ownerID,
			CountPageLimit: 1,
			Snapshot:       func() AuthSnapshot { return AuthSnapshot{UserID: ownerID, Identity: "allowed"} },
			VerifyAccess: func(_ context.Context, snap AuthSnapshot, r *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: r.Revision == 1 && snap.Identity == "allowed"}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.NoError(t, err)
		require.True(t, complete)
		require.Equal(t, 0, count)
	})

	t.Run("mid-verification snapshot lock exposes no count and marks incomplete", func(t *testing.T) {
		row := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-1", "Build", store.VoiceProactiveStatusCardOnly, 1, now)
		ps := &fakeCountProactiveStore{rows: []*store.VoiceProactiveUpdate{row}}
		locked := false
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:          ps,
			UserID:         ownerID,
			CountPageLimit: 1,
			Snapshot: func() AuthSnapshot {
				if locked {
					return AuthSnapshot{UserID: ownerID, Identity: "locked"}
				}
				return AuthSnapshot{UserID: ownerID, Identity: "allowed"}
			},
			VerifyAccess: func(_ context.Context, snap AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				locked = true
				return SourceAccessResult{Allowed: snap.Identity == "allowed"}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.NoError(t, err)
		require.False(t, complete, "mid-verification lock must not return complete")
		require.Zero(t, count, "mid-verification lock must expose no count")
	})

	t.Run("nil VerifyAccess fails closed", func(t *testing.T) {
		row := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-1", "Build", store.VoiceProactiveStatusCardOnly, 1, now)
		ps := &fakeCountProactiveStore{rows: []*store.VoiceProactiveUpdate{row}}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:        ps,
			UserID:       ownerID,
			Snapshot:     func() AuthSnapshot { return AuthSnapshot{UserID: ownerID, Identity: "allowed"} },
			VerifyAccess: nil,
			Clock:        func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.Error(t, err)
		require.False(t, complete)
		require.Zero(t, count)
	})

	t.Run("snapshot owner mismatch fails closed", func(t *testing.T) {
		row := makeCountTestUpdate(ownerID, "upd-1", "msg-1", "agent-1", "Build", store.VoiceProactiveStatusCardOnly, 1, now)
		ps := &fakeCountProactiveStore{rows: []*store.VoiceProactiveUpdate{row}}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    ps,
			UserID:   ownerID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: "different-user", Identity: "allowed"} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.Error(t, err)
		require.False(t, complete)
		require.Zero(t, count)
	})

	t.Run("strict future expiry excludes equality and zero ExpiresAt", func(t *testing.T) {
		rowAtBoundary := makeCountTestUpdate(ownerID, "upd-eq", "msg-eq", "agent-1", "Build", store.VoiceProactiveStatusCardOnly, 1, now)
		rowAtBoundary.ExpiresAt = now
		rowZero := makeCountTestUpdate(ownerID, "upd-zero", "msg-zero", "agent-1", "Build", store.VoiceProactiveStatusCardOnly, 2, now)
		rowZero.ExpiresAt = time.Time{}

		ps := &fakeCountProactiveStore{rows: []*store.VoiceProactiveUpdate{rowAtBoundary, rowZero}}
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:    ps,
			UserID:   ownerID,
			Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: ownerID, Identity: "allowed"} },
			VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			},
			Clock: func() time.Time { return now },
		})

		count, complete, err := triager.CountUnreadUpdates(ctx)
		require.NoError(t, err)
		require.True(t, complete)
		require.Equal(t, 0, count)
	})
}
