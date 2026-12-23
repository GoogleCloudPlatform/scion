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

package entadapter_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestVoiceProactiveStore_PreferencesAndDeviceCAS(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	vp := cs.VoiceProactive()

	ownerID := uuid.NewString()
	agentID := uuid.NewString()

	// Defaults when absent.
	prefs, err := vp.GetPreferences(ctx, ownerID)
	require.NoError(t, err)
	require.False(t, prefs.Enabled)
	require.Equal(t, store.VoiceProactiveDeliveryCardsOnly, prefs.DeliveryMode)
	require.Equal(t, store.VoiceProactiveProjectScopeNone, prefs.ProjectScope)
	require.Equal(t, int64(0), prefs.Revision)

	// Create with expectedRevision=0.
	prefs.Enabled = true
	prefs.ProjectScope = store.VoiceProactiveProjectScopeAll
	saved, err := vp.SavePreferences(ctx, prefs, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), saved.Revision)
	require.True(t, saved.Enabled)

	// Duplicate create (expectedRevision=0) conflicts.
	_, err = vp.SavePreferences(ctx, prefs, 0)
	require.ErrorIs(t, err, store.ErrRevisionConflict)

	// Stale revision conflicts.
	_, err = vp.SavePreferences(ctx, saved, 99)
	require.ErrorIs(t, err, store.ErrRevisionConflict)

	// MuteAgentSource atomically appends and bumps revision.
	mutedPrefs, err := vp.MuteAgentSource(ctx, ownerID, agentID)
	require.NoError(t, err)
	require.Equal(t, int64(2), mutedPrefs.Revision)
	require.Contains(t, mutedPrefs.MutedAgentIDs, agentID)

	// Device permission defaults, CAS, and TouchDeviceLastSeen (no revision bump).
	installID := "vi_test_install_01"
	perm, err := vp.GetDevicePermission(ctx, ownerID, installID)
	require.NoError(t, err)
	require.False(t, perm.AllowAnnouncements)
	require.False(t, perm.Muted)
	require.Equal(t, int64(0), perm.Revision)

	perm.AllowAnnouncements = true
	perm.DeviceLabel = "This laptop"
	savedPerm, err := vp.SaveDevicePermission(ctx, perm, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), savedPerm.Revision)

	_, err = vp.SaveDevicePermission(ctx, savedPerm, 0)
	require.ErrorIs(t, err, store.ErrRevisionConflict)

	later := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
	require.NoError(t, vp.TouchDeviceLastSeen(ctx, ownerID, installID, later))
	reloadedPerm, err := vp.GetDevicePermission(ctx, ownerID, installID)
	require.NoError(t, err)
	require.Equal(t, int64(1), reloadedPerm.Revision)
	require.Equal(t, later, reloadedPerm.LastSeenAt.UTC())
}

func TestVoiceProactiveStore_UpdatesCursorDedupeAndCAS(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	vp := cs.VoiceProactive()

	ownerID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()
	convID := uuid.NewString()
	msg1ID := uuid.NewString()
	msg2ID := uuid.NewString()

	u1, err := vp.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + msg1ID,
		SourceMessageID:      msg1ID,
		SourceConversationID: convID,
		ProjectID:            projID,
		SenderAgentID:        agentID,
		SenderAgentSlug:      "build",
		ProjectSlug:          "atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		Topic:                "release-test",
		TopicRevision:        1,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              "Release blocked on failing test.",
		IdempotencyKey:       "idem-1",
		DeliveryStatus:       store.VoiceProactiveStatusPending,
		AttemptState:         store.VoiceProactiveAttemptNone,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), u1.CursorSeq)
	require.Equal(t, int64(1), u1.Revision)

	// FindDuplicateUpdate matches by idempotency key.
	dup, err := vp.FindDuplicateUpdate(ctx, ownerID, projID, agentID, store.VoiceProactiveCategoryBlocker, "idem-1", "release-test", nil, store.VoiceProactiveTopicOpen, "Release blocked on failing test.")
	require.NoError(t, err)
	require.NotNil(t, dup)
	require.Equal(t, u1.ID, dup.ID)

	// Supersede prior topic rows and create revision 2.
	require.NoError(t, vp.SupersedeTopicUpdates(ctx, ownerID, projID, agentID, "release-test", store.VoiceProactiveStatusSuperseded, time.Now().UTC()))
	u2, err := vp.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + msg2ID,
		SourceMessageID:      msg2ID,
		SourceConversationID: convID,
		ProjectID:            projID,
		SenderAgentID:        agentID,
		SenderAgentSlug:      "build",
		ProjectSlug:          "atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		Topic:                "release-test",
		TopicRevision:        2,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              "Release still blocked on integration test.",
		DeliveryStatus:       store.VoiceProactiveStatusPending,
		AttemptState:         store.VoiceProactiveAttemptNone,
	})
	require.NoError(t, err)
	require.Greater(t, u2.CursorSeq, u1.CursorSeq)

	// ListUpdates without archived hides superseded u1.
	active, err := vp.ListUpdates(ctx, ownerID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 50, IncludeArchived: false})
	require.NoError(t, err)
	require.Len(t, active, 1)
	require.Equal(t, u2.ID, active[0].ID)

	// UpdateItemCAS rejects stale revision and advances cursor_seq on valid revision.
	u2.DeliveryStatus = store.VoiceProactiveStatusDismissed
	_, err = vp.UpdateItemCAS(ctx, u2, 99)
	require.ErrorIs(t, err, store.ErrRevisionConflict)

	updated, err := vp.UpdateItemCAS(ctx, u2, 1)
	require.NoError(t, err)
	require.Equal(t, int64(2), updated.Revision)
	require.Greater(t, updated.CursorSeq, u2.CursorSeq)

	// DeleteUserProactiveData cleans up all rows for owner.
	require.NoError(t, vp.DeleteUserProactiveData(ctx, ownerID))
	allAfter, err := vp.ListUpdates(ctx, ownerID, store.VoiceProactiveUpdateListOptions{Cursor: 0, Limit: 50, IncludeArchived: true})
	require.NoError(t, err)
	require.Empty(t, allAfter)
}

func TestVoiceProactiveStore_ConcurrentCursorSeqAllocation(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	vp := cs.VoiceProactive()

	ownerID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()
	convID := uuid.NewString()

	// Seed one initial row to exercise concurrent UpdateItemCAS alongside CreateUpdate.
	baseMsgID := uuid.NewString()
	seed, err := vp.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + baseMsgID,
		SourceMessageID:      baseMsgID,
		SourceConversationID: convID,
		ProjectID:            projID,
		SenderAgentID:        agentID,
		SenderAgentSlug:      "build",
		ProjectSlug:          "atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		TopicRevision:        1,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              "Seed update",
		DeliveryStatus:       store.VoiceProactiveStatusPending,
		AttemptState:         store.VoiceProactiveAttemptNone,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), seed.CursorSeq)

	const workers = 12
	var wg sync.WaitGroup
	seqs := make(chan int64, workers+1)
	errs := make(chan error, workers+1)

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			msgID := uuid.NewString()
			for range 10 {
				u, err := vp.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
					OwnerUserID:          ownerID,
					SourceKey:            "message:" + msgID,
					SourceMessageID:      msgID,
					SourceConversationID: convID,
					ProjectID:            projID,
					SenderAgentID:        agentID,
					SenderAgentSlug:      "build",
					ProjectSlug:          "atlas",
					Category:             store.VoiceProactiveCategoryCompletion,
					TopicRevision:        1,
					TopicState:           store.VoiceProactiveTopicOpen,
					Summary:              "Concurrent update",
					DeliveryStatus:       store.VoiceProactiveStatusPending,
					AttemptState:         store.VoiceProactiveAttemptNone,
				})
				if errors.Is(err, store.ErrTransient) {
					continue
				}
				if err != nil {
					errs <- err
					return
				}
				seqs <- u.CursorSeq
				return
			}
			errs <- errors.New("exhausted transient retries on CreateUpdate")
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		now := time.Now().UTC().Truncate(time.Microsecond)
		copyRow := *seed
		copyRow.SeenAt = &now
		for range 10 {
			updated, err := vp.UpdateItemCAS(ctx, &copyRow, seed.Revision)
			if errors.Is(err, store.ErrTransient) {
				continue
			}
			if err != nil {
				errs <- err
				return
			}
			seqs <- updated.CursorSeq
			return
		}
		errs <- errors.New("exhausted transient retries on UpdateItemCAS")
	}()

	wg.Wait()
	close(seqs)
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	seen := map[int64]bool{seed.CursorSeq: true}
	count := 0
	for seq := range seqs {
		require.False(t, seen[seq], "duplicate cursor_seq %d allocated concurrently", seq)
		seen[seq] = true
		count++
	}
	require.Equal(t, workers+1, count)

	// Verify SavePreferences(expectedRevision=0) promotes cleanly even after
	// CreateUpdate may have created a revision-0 lock anchor row.
	prefs := store.DefaultVoiceProactivePreferences(ownerID)
	prefs.Enabled = true
	prefs.ProjectScope = store.VoiceProactiveProjectScopeAll
	saved, err := vp.SavePreferences(ctx, prefs, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), saved.Revision)
	_, err = vp.SavePreferences(ctx, prefs, 0)
	require.ErrorIs(t, err, store.ErrRevisionConflict)
}

func TestVoiceProactiveStore_StandaloneRetryWindowAndSeenBounds(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	vp := cs.VoiceProactive()

	ownerID := uuid.NewString()
	projID := uuid.NewString()
	agentID := uuid.NewString()
	convID := uuid.NewString()

	// Fresh pending unseen standalone update matches immediate retry.
	msg1ID := uuid.NewString()
	fresh, err := vp.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + msg1ID,
		SourceMessageID:      msg1ID,
		SourceConversationID: convID,
		ProjectID:            projID,
		SenderAgentID:        agentID,
		SenderAgentSlug:      "build",
		ProjectSlug:          "atlas",
		Category:             store.VoiceProactiveCategoryCompletion,
		TopicRevision:        1,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              "Build green.",
		DeliveryStatus:       store.VoiceProactiveStatusPending,
		AttemptState:         store.VoiceProactiveAttemptNone,
	})
	require.NoError(t, err)

	dup, err := vp.FindDuplicateUpdate(ctx, ownerID, projID, agentID, store.VoiceProactiveCategoryCompletion, "", "", nil, store.VoiceProactiveTopicOpen, "Build green.")
	require.NoError(t, err)
	require.NotNil(t, dup)
	require.Equal(t, fresh.ID, dup.ID)

	// Once seen_at is set, standalone no-key retry no longer deduplicates.
	now := time.Now().UTC().Truncate(time.Microsecond)
	fresh.SeenAt = &now
	_, err = vp.UpdateItemCAS(ctx, fresh, fresh.Revision)
	require.NoError(t, err)

	dupAfterSeen, err := vp.FindDuplicateUpdate(ctx, ownerID, projID, agentID, store.VoiceProactiveCategoryCompletion, "", "", nil, store.VoiceProactiveTopicOpen, "Build green.")
	require.NoError(t, err)
	require.Nil(t, dupAfterSeen)

	// A pending unseen row older than 2 minutes does not match standalone no-key retry.
	msg2ID := uuid.NewString()
	_, err = vp.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + msg2ID,
		SourceMessageID:      msg2ID,
		SourceConversationID: convID,
		ProjectID:            projID,
		SenderAgentID:        agentID,
		SenderAgentSlug:      "build",
		ProjectSlug:          "atlas",
		Category:             store.VoiceProactiveCategoryCompletion,
		TopicRevision:        1,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              "Old build green.",
		DeliveryStatus:       store.VoiceProactiveStatusPending,
		AttemptState:         store.VoiceProactiveAttemptNone,
		CreatedAt:            now.Add(-5 * time.Minute),
	})
	require.NoError(t, err)

	dupOld, err := vp.FindDuplicateUpdate(ctx, ownerID, projID, agentID, store.VoiceProactiveCategoryCompletion, "", "", nil, store.VoiceProactiveTopicOpen, "Old build green.")
	require.NoError(t, err)
	require.Nil(t, dupOld)
}
