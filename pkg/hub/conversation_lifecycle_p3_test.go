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

package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func setConversationLastActivity(t *testing.T, ctx context.Context, db *sql.DB, convID string, ts time.Time) {
	t.Helper()
	res, err := db.ExecContext(ctx, `UPDATE conversations SET last_activity_at = ? WHERE id = ?`, ts.UTC().Truncate(time.Microsecond), convID)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
}

func doBulkRequestAsUser(t *testing.T, srv *Server, user *store.User, body any) *httptest.ResponseRecorder {
	t.Helper()
	return doRequestAsUser(t, srv, user, http.MethodPost, "/api/v1/conversations/bulk", body)
}

// TestConversationLifecycle_Bulk_DirectDryRunExecuteAndScoping covers design
// §9 criterion 8: default dry-run, peerKind default "agent", inactiveBefore
// precedence over inactiveDays, oldest-first order, preview == execute set,
// includeArchived on delete, per-item lifecycle events, and caller scoping.
func TestConversationLifecycle_Bulk_DirectDryRunExecuteAndScoping(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, db, alice, bob, project, agent1, events := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	agent2 := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "life-bot-2",
		Name:      "Life Bot Two",
		ProjectID: project.ID,
		OwnerID:   alice.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent2))

	now := time.Now().UTC().Truncate(time.Microsecond)
	old100 := now.Add(-100 * 24 * time.Hour)
	old80 := now.Add(-80 * 24 * time.Hour)
	recent5 := now.Add(-5 * 24 * time.Hour)

	// Alice's DMs:
	// - dmAgentOld: 100d old (oldest)
	// - dmAgentMid: 80d old
	// - dmUserOld:  95d old (user<->user, excluded by default peerKind="agent")
	// - dmBobAgentOld: Bob's DM with agent1 (120d old) — MUST never be visible/acted on by Alice.
	dmAgent1Key := makeDMKey(agent1.ID, alice.ID)
	dmAgent1 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmAgent1Key, "user", alice.ID, "agent", agent1.ID)
	setConversationLastActivity(t, ctx, db, dmAgent1.ID, old100)

	dmAgent2Key := makeDMKey(agent2.ID, alice.ID)
	dmAgent2 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmAgent2Key, "user", alice.ID, "agent", agent2.ID)
	setConversationLastActivity(t, ctx, db, dmAgent2.ID, old80)

	dmUserKey := mustDMKey(t, "user", alice.ID, "user", bob.ID)
	dmUser := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmUserKey, "user", alice.ID, "user", bob.ID)
	setConversationLastActivity(t, ctx, db, dmUser.ID, now.Add(-95*24*time.Hour))

	// Recent agent DM (5d old) — never selected.
	agent3 := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "life-bot-3",
		Name:      "Life Bot Three",
		ProjectID: project.ID,
		OwnerID:   alice.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent3))
	dmRecentKey := makeDMKey(agent3.ID, alice.ID)
	dmRecent := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmRecentKey, "user", alice.ID, "agent", agent3.ID)
	setConversationLastActivity(t, ctx, db, dmRecent.ID, recent5)

	// Bob's old DM with agent1 — different caller.
	bobDMKey := makeDMKey(agent1.ID, bob.ID)
	bobDM := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", bobDMKey, "user", bob.ID, "agent", agent1.ID)
	setConversationLastActivity(t, ctx, db, bobDM.ID, now.Add(-120*24*time.Hour))

	// 1. Default dryRun (omitted) + default kinds (["direct"]) + default peerKind ("agent").
	rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":       "archive",
		"inactiveDays": 60,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var preview bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &preview))
	assert.True(t, preview.DryRun, "dryRun must default to true when omitted")
	assert.Equal(t, "archive", preview.Action)
	assert.False(t, preview.Truncated)
	require.Len(t, preview.Items, 2, "must include only Alice's 2 old agent DMs")
	// Oldest activity first.
	assert.Equal(t, dmAgent1.ID, preview.Items[0].ConversationID)
	assert.Equal(t, "would_archive", preview.Items[0].Status)
	assert.Nil(t, preview.Items[0].Reason)
	require.NotNil(t, preview.Items[0].Peer)
	assert.Equal(t, "agent", preview.Items[0].Peer.Kind)
	assert.Equal(t, "Life Bot", preview.Items[0].Peer.Name)
	assert.Equal(t, dmAgent2.ID, preview.Items[1].ConversationID)
	assert.Equal(t, "would_archive", preview.Items[1].Status)

	// Dry-run must not mutate anything or publish events.
	c1, err := s.GetConversation(ctx, dmAgent1.ID)
	require.NoError(t, err)
	assert.Nil(t, c1.ArchivedAt)
	assert.Empty(t, events.snapshot())

	// 2. inactiveBefore wins over inactiveDays when both are supplied.
	cutoff90 := now.Add(-90 * 24 * time.Hour)
	rec = doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":         "archive",
		"inactiveDays":   1, // would match dmRecent too if used
		"inactiveBefore": cutoff90.Format(time.RFC3339Nano),
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var beforeResp bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &beforeResp))
	require.Len(t, beforeResp.Items, 1)
	assert.Equal(t, dmAgent1.ID, beforeResp.Items[0].ConversationID)
	assert.True(t, beforeResp.InactiveBefore.Equal(cutoff90))

	// 3. Execute archive using preview's echoed inactiveBefore.
	rec = doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":         "archive",
		"inactiveBefore": preview.InactiveBefore.Format(time.RFC3339Nano),
		"dryRun":         false,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var execArchive bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &execArchive))
	assert.False(t, execArchive.DryRun)
	require.Len(t, execArchive.Items, 2)
	assert.Equal(t, dmAgent1.ID, execArchive.Items[0].ConversationID)
	assert.Equal(t, "archived", execArchive.Items[0].Status)
	assert.NotNil(t, execArchive.Items[0].ArchivedAt)
	assert.Equal(t, dmAgent2.ID, execArchive.Items[1].ConversationID)
	assert.Equal(t, "archived", execArchive.Items[1].Status)
	assert.NotNil(t, execArchive.Items[1].ArchivedAt)

	// Verify 2 DM lifecycle "archived" events were emitted, and Bob's DM is untouched.
	evSnap := events.snapshot()
	require.Len(t, evSnap, 2)
	assert.Equal(t, "archived", evSnap[0].action)
	assert.Equal(t, "archived", evSnap[1].action)
	bobConv, err := s.GetConversation(ctx, bobDM.ID)
	require.NoError(t, err)
	assert.Nil(t, bobConv.ArchivedAt, "another user's DM must not be archived")

	// 4. Delete with includeArchived=false skips archived DMs; peerKind="any" picks up dmUser.
	rec = doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":          "delete",
		"inactiveDays":    60,
		"peerKind":        "any",
		"includeArchived": false,
		"dryRun":          true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var delExcl bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &delExcl))
	require.Len(t, delExcl.Items, 1)
	assert.Equal(t, dmUser.ID, delExcl.Items[0].ConversationID)
	assert.Equal(t, "would_delete", delExcl.Items[0].Status)

	// 5. Delete with default includeArchived=true (omitted) deletes the archived agent DMs too.
	rec = doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":       "delete",
		"inactiveDays": 60,
		"peerKind":     "agent",
		"dryRun":       false,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var delExec bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &delExec))
	require.Len(t, delExec.Items, 2)
	assert.Equal(t, "deleted", delExec.Items[0].Status)
	assert.Equal(t, "deleted", delExec.Items[1].Status)

	// Both agent DMs are now soft-deleted; Bob's DM and Alice's recent DM remain live.
	_, err = s.GetConversation(ctx, dmAgent1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetConversation(ctx, dmAgent2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetConversation(ctx, dmRecent.ID)
	assert.NoError(t, err)
	_, err = s.GetConversation(ctx, bobDM.ID)
	assert.NoError(t, err)

	// 6. Validation errors.
	badRequests := []map[string]any{
		{"action": "unarchive", "inactiveDays": 10},
		{"action": "archive"},
		{"action": "archive", "inactiveDays": 0},
		{"action": "archive", "inactiveDays": 10, "kinds": []string{"group"}},
		{"action": "archive", "inactiveDays": 10, "kinds": []string{"direct"}, "projectId": project.ID},
		{"action": "archive", "inactiveDays": 10, "includeArchived": true},
		{"action": "delete", "inactiveDays": 10, "limit": 0},
		{"action": "delete", "inactiveDays": 10, "peerKind": "bot"},
		{"action": "delete", "inactiveDays": 10, "kinds": []string{"channel"}},
	}
	for i, body := range badRequests {
		rec = doBulkRequestAsUser(t, srv, alice, body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "case %d: %s", i, rec.Body.String())
	}

	// Non-POST returns 405.
	rec = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/conversations/bulk", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

// bulkRaceWCS wraps WebChatStore so tests can mutate last_activity_at right
// before each store-level lifecycle transaction executes, proving the
// in-transaction inactivity predicate is enforced for every item type.
type bulkRaceWCS struct {
	WebChatStore
	onSoftDeleteDM func(ctx context.Context, dmKey, expectConvID string)
	onDeleteTopic  func(ctx context.Context, topicID string)
	onArchiveTopic func(ctx context.Context, topicID string)
}

func (w *bulkRaceWCS) SoftDeleteDM(ctx context.Context, dmKey, expectConvID string, inactiveBefore *time.Time) (string, error) {
	if w.onSoftDeleteDM != nil {
		w.onSoftDeleteDM(ctx, dmKey, expectConvID)
	}
	return w.WebChatStore.SoftDeleteDM(ctx, dmKey, expectConvID, inactiveBefore)
}

func (w *bulkRaceWCS) DeleteTopicWithOptions(ctx context.Context, topicID string, opts DeleteTopicOptions) error {
	if w.onDeleteTopic != nil {
		w.onDeleteTopic(ctx, topicID)
	}
	return w.WebChatStore.DeleteTopicWithOptions(ctx, topicID, opts)
}

func (w *bulkRaceWCS) ArchiveTopicGuarded(ctx context.Context, topicID string, at *time.Time, inactiveBefore *time.Time) error {
	if w.onArchiveTopic != nil {
		w.onArchiveTopic(ctx, topicID)
	}
	return w.WebChatStore.ArchiveTopicGuarded(ctx, topicID, at, inactiveBefore)
}

type hookEventPublisher struct {
	*lifecycleEventRecorder
	onDMLifecycle func(dmKey, action, convID string)
}

func (h *hookEventPublisher) PublishChatDMLifecycleEvent(ctx context.Context, dmKey, action, conversationID string) {
	h.lifecycleEventRecorder.PublishChatDMLifecycleEvent(ctx, dmKey, action, conversationID)
	if h.onDMLifecycle != nil {
		h.onDMLifecycle(dmKey, action, conversationID)
	}
}

// TestConversationLifecycle_Bulk_InactiveDaysBoundsAndFutureCutoff verifies
// that huge inactiveDays values cannot overflow time.Duration into a future
// cutoff and that explicit future inactiveBefore timestamps are refused.
func TestConversationLifecycle_Bulk_InactiveDaysBoundsAndFutureCutoff(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, db, alice, _, _, agent, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	// Seed a conversation active right now — must never be selected by valid max bounds.
	dmKey := makeDMKey(agent.ID, alice.ID)
	dmNow := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmKey, "user", alice.ID, "agent", agent.ID)
	setConversationLastActivity(t, ctx, db, dmNow.ID, time.Now().UTC().Truncate(time.Microsecond))

	// Overflow value (106752 * 24h overflows int64 nanoseconds) and above max (36501).
	for _, days := range []int{0, -5, 36501, 106752, 1000000} {
		rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
			"action":       "archive",
			"inactiveDays": days,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "days=%d body=%s", days, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "validation_error", "days=%d", days)
	}

	// Explicit future inactiveBefore must be refused with 400 validation_error.
	future := time.Now().UTC().Add(time.Hour)
	rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":         "delete",
		"inactiveBefore": future.Format(time.RFC3339Nano),
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "validation_error")

	// Boundary values: inactiveDays=36500 and inactiveDays=1 succeed and select nothing active today.
	for _, days := range []int{1, 36500} {
		rec = doBulkRequestAsUser(t, srv, alice, map[string]any{
			"action":       "archive",
			"inactiveDays": days,
		})
		require.Equal(t, http.StatusOK, rec.Code, "days=%d body=%s", days, rec.Body.String())
		var resp bulkLifecycleResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Empty(t, resp.Items, "active conversation must not be selected for days=%d", days)
		assert.False(t, resp.InactiveBefore.After(time.Now().UTC()))
	}
}

// TestConversationLifecycle_Bulk_BecameActiveSkip verifies that when a
// conversation receives activity between candidate selection and the per-item
// transaction, bulk reports skipped/became_active without aborting the rest of
// the batch, across all four item paths: DM delete, DM archive, group delete,
// and group archive.
func TestConversationLifecycle_Bulk_BecameActiveSkip(t *testing.T) {
	t.Run("direct_delete", func(t *testing.T) {
		ctx := context.Background()
		srv, s, wcs, db, alice, _, project, agent1, events := setupLifecycleHub(t)
		enableConversationLifecycleExperiment(t, srv, true)

		agent2 := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "active-bot-2",
			Name:      "Active Bot Two",
			ProjectID: project.ID,
			OwnerID:   alice.ID,
		}
		require.NoError(t, s.CreateAgent(ctx, agent2))

		now := time.Now().UTC().Truncate(time.Microsecond)
		cutoff := now.Add(-30 * 24 * time.Hour)

		dm1 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", makeDMKey(agent1.ID, alice.ID), "user", alice.ID, "agent", agent1.ID)
		setConversationLastActivity(t, ctx, db, dm1.ID, now.Add(-100*24*time.Hour))

		dm2 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", makeDMKey(agent2.ID, alice.ID), "user", alice.ID, "agent", agent2.ID)
		setConversationLastActivity(t, ctx, db, dm2.ID, now.Add(-90*24*time.Hour))

		srv.SetWebChatStore(&bulkRaceWCS{
			WebChatStore: wcs,
			onSoftDeleteDM: func(ctx context.Context, key, expectConvID string) {
				if expectConvID == dm1.ID {
					setConversationLastActivity(t, ctx, db, dm1.ID, now)
				}
			},
		})

		rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
			"action":         "delete",
			"inactiveBefore": cutoff.Format(time.RFC3339Nano),
			"dryRun":         false,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp bulkLifecycleResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 2)
		assert.Equal(t, dm1.ID, resp.Items[0].ConversationID)
		assert.Equal(t, "skipped", resp.Items[0].Status)
		require.NotNil(t, resp.Items[0].Reason)
		assert.Equal(t, "became_active", *resp.Items[0].Reason)
		assert.Equal(t, dm2.ID, resp.Items[1].ConversationID)
		assert.Equal(t, "deleted", resp.Items[1].Status)

		_, err := s.GetConversation(ctx, dm1.ID)
		assert.NoError(t, err)
		_, err = s.GetConversation(ctx, dm2.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)
		assert.Len(t, events.snapshot(), 1)
	})

	t.Run("direct_archive", func(t *testing.T) {
		ctx := context.Background()
		srv, s, wcs, db, alice, _, project, agent1, events := setupLifecycleHub(t)
		enableConversationLifecycleExperiment(t, srv, true)

		agent2 := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "arch-race-bot-2",
			Name:      "Arch Race Bot Two",
			ProjectID: project.ID,
			OwnerID:   alice.ID,
		}
		require.NoError(t, s.CreateAgent(ctx, agent2))

		now := time.Now().UTC().Truncate(time.Microsecond)
		cutoff := now.Add(-30 * 24 * time.Hour)

		dm1 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", makeDMKey(agent1.ID, alice.ID), "user", alice.ID, "agent", agent1.ID)
		setConversationLastActivity(t, ctx, db, dm1.ID, now.Add(-100*24*time.Hour))

		dm2 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", makeDMKey(agent2.ID, alice.ID), "user", alice.ID, "agent", agent2.ID)
		setConversationLastActivity(t, ctx, db, dm2.ID, now.Add(-90*24*time.Hour))

		// After dm1 archives (its event publishes), bump dm2's last_activity_at
		// right before dm2's SetConversationArchived executes.
		srv.events = &hookEventPublisher{
			lifecycleEventRecorder: events,
			onDMLifecycle: func(dmKey, action, convID string) {
				if convID == dm1.ID && action == "archived" {
					setConversationLastActivity(t, ctx, db, dm2.ID, now)
				}
			},
		}

		rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
			"action":         "archive",
			"inactiveBefore": cutoff.Format(time.RFC3339Nano),
			"dryRun":         false,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp bulkLifecycleResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 2)
		assert.Equal(t, dm1.ID, resp.Items[0].ConversationID)
		assert.Equal(t, "archived", resp.Items[0].Status)
		assert.Equal(t, dm2.ID, resp.Items[1].ConversationID)
		assert.Equal(t, "skipped", resp.Items[1].Status)
		require.NotNil(t, resp.Items[1].Reason)
		assert.Equal(t, "became_active", *resp.Items[1].Reason)

		c1, err := s.GetConversation(ctx, dm1.ID)
		require.NoError(t, err)
		assert.NotNil(t, c1.ArchivedAt)
		c2, err := s.GetConversation(ctx, dm2.ID)
		require.NoError(t, err)
		assert.Nil(t, c2.ArchivedAt, "dm2 became active and must remain unarchived")
		assert.Len(t, events.snapshot(), 1)
	})

	t.Run("group_archive", func(t *testing.T) {
		ctx := context.Background()
		srv, s, wcs, db, alice, _, project, _, events := setupLifecycleHub(t)
		enableConversationLifecycleExperiment(t, srv, true)

		now := time.Now().UTC().Truncate(time.Microsecond)
		cutoff := now.Add(-30 * 24 * time.Hour)

		t1, c1 := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "t-one", alice.ID, true)
		t2, c2 := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "t-two", alice.ID, false)
		_, c3 := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "t-three", alice.ID, false)
		setConversationLastActivity(t, ctx, db, c1.ID, now.Add(-110*24*time.Hour))
		setConversationLastActivity(t, ctx, db, c2.ID, now.Add(-100*24*time.Hour))
		setConversationLastActivity(t, ctx, db, c3.ID, now.Add(-5*24*time.Hour)) // recent anchor

		srv.SetWebChatStore(&bulkRaceWCS{
			WebChatStore: wcs,
			onArchiveTopic: func(ctx context.Context, topicID string) {
				if topicID == t1.ID {
					setConversationLastActivity(t, ctx, db, c1.ID, now)
				}
			},
		})

		rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
			"action":         "archive",
			"inactiveBefore": cutoff.Format(time.RFC3339Nano),
			"kinds":          []string{"group"},
			"projectId":      project.ID,
			"dryRun":         false,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp bulkLifecycleResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 2)
		assert.Equal(t, t1.ID, resp.Items[0].Key)
		assert.Equal(t, "skipped", resp.Items[0].Status)
		require.NotNil(t, resp.Items[0].Reason)
		assert.Equal(t, "became_active", *resp.Items[0].Reason)
		assert.Equal(t, t2.ID, resp.Items[1].Key)
		assert.Equal(t, "archived", resp.Items[1].Status)

		got1, err := s.GetConversation(ctx, c1.ID)
		require.NoError(t, err)
		assert.Nil(t, got1.ArchivedAt, "t1 became active and must remain unarchived")
		got2, err := s.GetConversation(ctx, c2.ID)
		require.NoError(t, err)
		assert.NotNil(t, got2.ArchivedAt)
		assert.Len(t, events.topicSnapshot(), 1)
	})

	t.Run("group_delete", func(t *testing.T) {
		ctx := context.Background()
		srv, s, wcs, db, alice, _, project, _, events := setupLifecycleHub(t)
		enableConversationLifecycleExperiment(t, srv, true)

		now := time.Now().UTC().Truncate(time.Microsecond)
		cutoff := now.Add(-30 * 24 * time.Hour)

		t1, c1 := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "d-one", alice.ID, true)
		t2, c2 := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "d-two", alice.ID, false)
		_, c3 := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "d-three", alice.ID, false)
		setConversationLastActivity(t, ctx, db, c1.ID, now.Add(-110*24*time.Hour))
		setConversationLastActivity(t, ctx, db, c2.ID, now.Add(-100*24*time.Hour))
		setConversationLastActivity(t, ctx, db, c3.ID, now.Add(-5*24*time.Hour)) // recent anchor

		srv.SetWebChatStore(&bulkRaceWCS{
			WebChatStore: wcs,
			onDeleteTopic: func(ctx context.Context, topicID string) {
				if topicID == t1.ID {
					setConversationLastActivity(t, ctx, db, c1.ID, now)
				}
			},
		})

		rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
			"action":         "delete",
			"inactiveBefore": cutoff.Format(time.RFC3339Nano),
			"kinds":          []string{"group"},
			"projectId":      project.ID,
			"dryRun":         false,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp bulkLifecycleResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 2)
		assert.Equal(t, t1.ID, resp.Items[0].Key)
		assert.Equal(t, "skipped", resp.Items[0].Status)
		require.NotNil(t, resp.Items[0].Reason)
		assert.Equal(t, "became_active", *resp.Items[0].Reason)
		assert.Equal(t, t2.ID, resp.Items[1].Key)
		assert.Equal(t, "deleted", resp.Items[1].Status)

		_, err := s.GetConversation(ctx, c1.ID)
		assert.NoError(t, err, "t1 became active and must remain live")
		_, err = s.GetConversation(ctx, c2.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)
		assert.Len(t, events.topicSnapshot(), 1)
	})
}

// TestConversationLifecycle_Bulk_GroupLastThreadAndProjectScoping covers
// design §9 criterion 6 (bulk last-thread skip) and criterion 8 (project scoping).
func TestConversationLifecycle_Bulk_GroupLastThreadAndProjectScoping(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, db, alice, _, projectA, _, events := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	projectB := &store.Project{ID: api.NewUUID(), Slug: "bulk-proj-b", Name: "Bulk Project B"}
	require.NoError(t, s.CreateProject(ctx, projectB))
	createTestUserWithProjectRole(t, s, alice.ID, alice.Email, projectB.ID, store.ProjectRoleMember)

	now := time.Now().UTC().Truncate(time.Microsecond)
	t1, c1 := seedLifecycleTopic(t, ctx, s, wcs, projectA.ID, "alpha", alice.ID, true)
	t2, c2 := seedLifecycleTopic(t, ctx, s, wcs, projectA.ID, "beta", alice.ID, false)
	t3, c3 := seedLifecycleTopic(t, ctx, s, wcs, projectA.ID, "gamma-archived", alice.ID, false)

	// Project B has 2 old threads that must remain completely untouched.
	_, b1 := seedLifecycleTopic(t, ctx, s, wcs, projectB.ID, "b-one", alice.ID, true)
	_, b2 := seedLifecycleTopic(t, ctx, s, wcs, projectB.ID, "b-two", alice.ID, false)

	setConversationLastActivity(t, ctx, db, c3.ID, now.Add(-120*24*time.Hour))
	setConversationLastActivity(t, ctx, db, c1.ID, now.Add(-110*24*time.Hour))
	setConversationLastActivity(t, ctx, db, c2.ID, now.Add(-100*24*time.Hour))
	setConversationLastActivity(t, ctx, db, b1.ID, now.Add(-150*24*time.Hour))
	setConversationLastActivity(t, ctx, db, b2.ID, now.Add(-140*24*time.Hour))

	// Archive t3 beforehand so Project A has 2 active (t1, t2) + 1 archived (t3).
	archAt := now.Add(-50 * 24 * time.Hour)
	require.NoError(t, wcs.ArchiveTopicGuarded(ctx, t3.ID, &archAt, nil))

	// 1. Bulk archive dry-run on Project A: t1 would_archive, t2 skipped/last_thread.
	rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":       "archive",
		"inactiveDays": 60,
		"kinds":        []string{"group"},
		"projectId":    projectA.ID,
		"dryRun":       true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var archPreview bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &archPreview))
	require.Len(t, archPreview.Items, 2)
	assert.Equal(t, c1.ID, archPreview.Items[0].ConversationID)
	assert.Equal(t, "would_archive", archPreview.Items[0].Status)
	assert.Equal(t, c2.ID, archPreview.Items[1].ConversationID)
	assert.Equal(t, "skipped", archPreview.Items[1].Status)
	require.NotNil(t, archPreview.Items[1].Reason)
	assert.Equal(t, "last_thread", *archPreview.Items[1].Reason)

	// 2. Bulk archive execute on Project A: archives t1, skips t2 (last_thread).
	rec = doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":         "archive",
		"inactiveBefore": archPreview.InactiveBefore.Format(time.RFC3339Nano),
		"kinds":          []string{"group"},
		"projectId":      projectA.ID,
		"dryRun":         false,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var archExec bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &archExec))
	require.Len(t, archExec.Items, 2)
	assert.Equal(t, "archived", archExec.Items[0].Status)
	assert.Equal(t, "skipped", archExec.Items[1].Status)
	require.NotNil(t, archExec.Items[1].Reason)
	assert.Equal(t, "last_thread", *archExec.Items[1].Reason)

	// 3. Bulk delete execute on Project A (includeArchived=true default):
	// t3 (archived) and t1 (archived) are deleted; t2 (sole active thread) is skipped/last_thread.
	rec = doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":       "delete",
		"inactiveDays": 60,
		"kinds":        []string{"group"},
		"projectId":    projectA.ID,
		"dryRun":       false,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var delExec bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &delExec))
	require.Len(t, delExec.Items, 3)
	assert.Equal(t, t3.ID, delExec.Items[0].Key)
	assert.Equal(t, "deleted", delExec.Items[0].Status)
	assert.Equal(t, t1.ID, delExec.Items[1].Key)
	assert.Equal(t, "deleted", delExec.Items[1].Status)
	assert.Equal(t, t2.ID, delExec.Items[2].Key)
	assert.Equal(t, "skipped", delExec.Items[2].Status)
	require.NotNil(t, delExec.Items[2].Reason)
	assert.Equal(t, "last_thread", *delExec.Items[2].Reason)

	// Topic events: 1 archived (t1) + 2 deleted (t3, t1).
	tEvents := events.topicSnapshot()
	require.Len(t, tEvents, 3)
	assert.Equal(t, "archived", tEvents[0].action)
	assert.Equal(t, "deleted", tEvents[1].action)
	assert.Equal(t, "deleted", tEvents[2].action)

	// Project B threads remain live and unarchived.
	for _, id := range []string{b1.ID, b2.ID} {
		bc, err := s.GetConversation(ctx, id)
		require.NoError(t, err)
		assert.Nil(t, bc.ArchivedAt)
	}
}

// TestConversationLifecycle_Bulk_LimitCap500AndTruncated verifies that limit is
// capped at 500 and truncated is set accurately.
func TestConversationLifecycle_Bulk_LimitCap500AndTruncated(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, db, alice, _, _, _, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	now := time.Now().UTC().Truncate(time.Microsecond)
	baseOld := now.Add(-120 * 24 * time.Hour)

	// Seed 502 inactive native agent DMs directly via SQL for speed.
	const total = 502
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	for i := 0; i < total; i++ {
		agentID := api.NewUUID()
		convID := api.NewUUID()
		dmKey := makeDMKey(agentID, alice.ID)
		ts := baseOld.Add(time.Duration(i) * time.Second)
		_, err := tx.ExecContext(ctx,
			`INSERT INTO conversations (id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, last_message_seq, created_at)
			 VALUES (?, 'direct', 'native', ?, '', '', 'active', ?, 0, ?)`,
			convID, dmKey, ts, ts)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx,
			`INSERT INTO webchat_dm (participant_id, conversation_key, peer_id, peer_kind, last_message_id, last_activity_at)
			 VALUES (?, ?, ?, 'agent', '', ?)`,
			alice.ID, dmKey, agentID, ts.Format(time.RFC3339Nano))
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	_ = s
	_ = wcs

	// Request limit=600 -> capped at 500, truncated=true.
	rec := doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":       "archive",
		"inactiveDays": 30,
		"limit":        600,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Len(t, resp.Items, 500)
	assert.True(t, resp.Truncated)

	// Small limit=2 -> returns 2 items, truncated=true.
	rec = doBulkRequestAsUser(t, srv, alice, map[string]any{
		"action":       "archive",
		"inactiveDays": 30,
		"limit":        2,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var smallResp bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &smallResp))
	assert.Len(t, smallResp.Items, 2)
	assert.True(t, smallResp.Truncated)
}

// TestConversationLifecycle_Bulk_AuthzMatrix covers design §9 criterion 7 & 8
// authz checks and is referenced by authzop catalog entry inbox.conversation.bulk.
func TestConversationLifecycle_Bulk_AuthzMatrix(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, db, alice, bob, project, agent, _ := setupLifecycleHub(t)

	otherProject := &store.Project{ID: api.NewUUID(), Slug: "bulk-authz-other", Name: "Other Project"}
	require.NoError(t, s.CreateProject(ctx, otherProject))
	createTestUserWithProjectRole(t, s, alice.ID, alice.Email, otherProject.ID, store.ProjectRoleMember)

	otherAgent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "other-proj-bot",
		Name:      "Other Proj Bot",
		ProjectID: otherProject.ID,
		OwnerID:   alice.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, otherAgent))

	now := time.Now().UTC().Truncate(time.Microsecond)
	old := now.Add(-100 * 24 * time.Hour)

	dmProjA := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", makeDMKey(agent.ID, alice.ID), "user", alice.ID, "agent", agent.ID)
	setConversationLastActivity(t, ctx, db, dmProjA.ID, old)
	dmProjB := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", makeDMKey(otherAgent.ID, alice.ID), "user", alice.ID, "agent", otherAgent.ID)
	setConversationLastActivity(t, ctx, db, dmProjB.ID, old)

	// 1. Experiment OFF -> 404.
	enableConversationLifecycleExperiment(t, srv, false)
	rec := doBulkRequestAsUser(t, srv, alice, map[string]any{"action": "archive", "inactiveDays": 30})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	enableConversationLifecycleExperiment(t, srv, true)

	// 2. Agent principal -> 403.
	agentTok, err := srv.GenerateAgentToken(agent.ID, agent.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)
	bodyBytes, _ := json.Marshal(map[string]any{"action": "archive", "inactiveDays": 30})
	agentReq := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/bulk", bytes.NewReader(bodyBytes))
	agentReq.Header.Set("Authorization", "Bearer "+agentTok)
	agentReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, agentReq)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 3. UAT without inbox:write (inbox:read only) -> 403.
	readOnlyTok := mintHubConfigToken(t, srv, alice.ID, projectBoundary(project.ID), "inbox:read", "agent:read")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/bulk", bytes.NewReader(bodyBytes))
	req.Header.Set("Authorization", "Bearer "+readOnlyTok)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 4. Project-A-scoped UAT with inbox:write + agent:read sees only Project A's agent DMs,
	// respects limit+truncated with memoized/early-stopped UAT evaluation, and is refused 403
	// when requesting group bulk on otherProject.
	agentA2 := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "proj-a-bot-2",
		Name:      "Proj A Bot Two",
		ProjectID: project.ID,
		OwnerID:   alice.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, agentA2))
	dmProjA2 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", makeDMKey(agentA2.ID, alice.ID), "user", alice.ID, "agent", agentA2.ID)
	setConversationLastActivity(t, ctx, db, dmProjA2.ID, old.Add(time.Hour))

	projATok := mintHubConfigToken(t, srv, alice.ID, projectBoundary(project.ID), "inbox:write", "agent:read", "project:read")
	req = httptest.NewRequest(http.MethodPost, "/api/v1/conversations/bulk", bytes.NewReader(bodyBytes))
	req.Header.Set("Authorization", "Bearer "+projATok)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var scopedResp bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &scopedResp))
	require.Len(t, scopedResp.Items, 2)
	assert.Equal(t, dmProjA.ID, scopedResp.Items[0].ConversationID)
	assert.Equal(t, dmProjA2.ID, scopedResp.Items[1].ConversationID)
	assert.False(t, scopedResp.Truncated)

	limitOneBody, _ := json.Marshal(map[string]any{"action": "archive", "inactiveDays": 30, "limit": 1})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/conversations/bulk", bytes.NewReader(limitOneBody))
	req.Header.Set("Authorization", "Bearer "+projATok)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var scopedLimitResp bulkLifecycleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &scopedLimitResp))
	require.Len(t, scopedLimitResp.Items, 1)
	assert.Equal(t, dmProjA.ID, scopedLimitResp.Items[0].ConversationID)
	assert.True(t, scopedLimitResp.Truncated)

	otherGroupBody, _ := json.Marshal(map[string]any{
		"action":       "archive",
		"inactiveDays": 30,
		"kinds":        []string{"group"},
		"projectId":    otherProject.ID,
	})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/conversations/bulk", bytes.NewReader(otherGroupBody))
	req.Header.Set("Authorization", "Bearer "+projATok)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 5. Group bulk by project reader without project.chat_post -> 403 chat_post_denied.
	viewer := &store.User{
		ID:          api.NewUUID(),
		Email:       fmt.Sprintf("bulk-viewer-%s@example.com", api.NewUUID()[:8]),
		DisplayName: "Bulk Viewer",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, viewer))
	createTestUserWithProjectRole(t, s, viewer.ID, viewer.Email, project.ID, store.ProjectRoleViewer)

	rec = doBulkRequestAsUser(t, srv, viewer, map[string]any{
		"action":       "archive",
		"inactiveDays": 30,
		"kinds":        []string{"group"},
		"projectId":    project.ID,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "chat_post_denied")
	assert.Contains(t, rec.Body.String(), ChatActionArchive)

	rec = doBulkRequestAsUser(t, srv, viewer, map[string]any{
		"action":       "delete",
		"inactiveDays": 30,
		"kinds":        []string{"group"},
		"projectId":    project.ID,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "chat_post_denied")
	assert.Contains(t, rec.Body.String(), ChatActionDelete)

	// 6. Group bulk by non-member user (bob has no project access to otherProject) -> 403.
	rec = doBulkRequestAsUser(t, srv, bob, map[string]any{
		"action":       "archive",
		"inactiveDays": 30,
		"kinds":        []string{"group"},
		"projectId":    otherProject.ID,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}
