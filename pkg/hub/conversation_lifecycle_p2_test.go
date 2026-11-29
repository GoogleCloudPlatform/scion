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
	"context"
	"encoding/json"
	"errors"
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

func seedLifecycleTopic(t *testing.T, ctx context.Context, s store.Store, wcs WebChatStore, projectID, name, createdBy string, isGeneral bool) (*WebChatTopic, *store.Conversation) {
	t.Helper()
	topicID := api.NewUUID()
	convID := api.NewUUID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := &store.Conversation{
		ID:             convID,
		ProjectID:      &projectID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    fmt.Sprintf("thread:%s:%s", projectID, topicID),
		DisplayName:    name,
		LastActivityAt: now,
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	topic := WebChatTopic{
		ID:             topicID,
		ProjectID:      projectID,
		Name:           name,
		IsGeneral:      isGeneral,
		ConversationID: convID,
		CreatedBy:      createdBy,
		CreatedAt:      now,
		LastActivityAt: now,
	}
	require.NoError(t, wcs.CreateTopic(ctx, topic))
	return &topic, conv
}

// staleIDSoftDeleteWCS wraps WebChatStore so that on SoftDeleteDM it simulates
// the exact concurrent race where GetConversation (step 3) saw conv1 live,
// then conv1 was tombstoned and conv2 was minted for the same DM key right
// before SoftDeleteDM executes with expectConvID == conv1.ID.
type staleIDSoftDeleteWCS struct {
	WebChatStore
	onSoftDelete func(ctx context.Context, dmKey, expectConvID string)
	called       bool
}

func (w *staleIDSoftDeleteWCS) SoftDeleteDM(ctx context.Context, dmKey, expectConvID string, inactiveBefore *time.Time) (string, error) {
	w.called = true
	if w.onSoftDelete != nil {
		w.onSoftDelete(ctx, dmKey, expectConvID)
	}
	return w.WebChatStore.SoftDeleteDM(ctx, dmKey, expectConvID, inactiveBefore)
}

// TestConversationLifecycle_DeleteDM_StaleIDReturns404AndLeavesConv2Live
// verifies that DELETE /api/v1/conversations/{id} maps store.ErrNotFound
// returned by SoftDeleteDM (when GetConversation saw conv1 live, then conv1
// was deleted and conv2 minted for the same DM key before SoftDeleteDM ran)
// to HTTP 404 (not 500) and leaves conv2 and its webchat_dm row intact.
func TestConversationLifecycle_DeleteDM_StaleIDReturns404AndLeavesConv2Live(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, _, agent, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	dmKey := makeDMKey(agent.ID, alice.ID)
	conv1 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmKey, "user", alice.ID, "agent", agent.ID)

	var conv2 *store.Conversation
	wrapper := &staleIDSoftDeleteWCS{
		WebChatStore: wcs,
		onSoftDelete: func(ctx context.Context, key, expectConvID string) {
			require.Equal(t, conv1.ID, expectConvID)
			// Tombstone conv1 and mint conv2 for the same DM key right before
			// the real SoftDeleteDM executes.
			_, err := wcs.SoftDeleteDM(ctx, key, conv1.ID, nil)
			require.NoError(t, err)
			conv2 = seedLifecycleDirectConversation(t, ctx, s, wcs, "native", key, "user", alice.ID, "agent", agent.ID)
		},
	}
	srv.SetWebChatStore(wrapper)

	// Step 3 (GetConversation) sees conv1 live; then SoftDeleteDM runs, finds
	// conv1 tombstoned and conv2 live, and returns store.ErrNotFound -> HTTP 404.
	rec := doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/conversations/"+conv1.ID, nil)
	require.True(t, wrapper.called, "DELETE handler must reach SoftDeleteDM")
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	require.NotNil(t, conv2)
	got2, err := s.GetConversation(ctx, conv2.ID)
	require.NoError(t, err)
	assert.Equal(t, conv2.ID, got2.ID)
	dms, err := wcs.ListDMs(ctx, alice.ID)
	require.NoError(t, err)
	require.Len(t, dms, 1)
	assert.Equal(t, dmKey, dms[0].ConversationKey)
}

// TestConversationLifecycle_ArchiveUnarchive_AuthzMatrix covers design §9
// criteria 3, 6, 7 and is referenced by authzop catalog entry
// inbox.conversation.archive.
func TestConversationLifecycle_ArchiveUnarchive_AuthzMatrix(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, bob, project, agent, eventRec := setupLifecycleHub(t)

	// Viewer with project.read but NOT project.chat_post.
	viewer := &store.User{ID: api.NewUUID(), Email: "viewer-p2@test.com", DisplayName: "Viewer", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(ctx, viewer))
	createTestUserWithProjectRole(t, s, viewer.ID, viewer.Email, project.ID, store.ProjectRoleViewer)

	dmKey := makeDMKey(agent.ID, alice.ID)
	dmConv := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmKey, "user", alice.ID, "agent", agent.ID)
	topicGen, genConv := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topicB, convB := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "design", alice.ID, false)

	// 1. Experiment OFF -> 404 for both archive and unarchive.
	enableConversationLifecycleExperiment(t, srv, false)
	rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+dmConv.ID+"/archive", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+dmConv.ID+"/unarchive", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	enableConversationLifecycleExperiment(t, srv, true)

	// 2. Agent principal -> 403.
	agentTok, err := srv.GenerateAgentToken(agent.ID, agent.ProjectID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)
	agentReq := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+dmConv.ID+"/archive", nil)
	agentReq.Header.Set("Authorization", "Bearer "+agentTok)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, agentReq)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 3. Non-participant on DM -> 404.
	rec = doRequestAsUser(t, srv, bob, http.MethodPost, "/api/v1/conversations/"+dmConv.ID+"/archive", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 4. Non-native surface -> 409 unsupported_surface.
	slackDM := seedLifecycleDirectConversation(t, ctx, s, wcs, "slack", makeDMKey(agent.ID, alice.ID), "user", alice.ID, "agent", agent.ID)
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+slackDM.ID+"/archive", nil)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "unsupported_surface")

	// 5. Unlinked group conversation -> 409 conversation_not_linked.
	unlinkedGroup := &store.Conversation{
		ID:          api.NewUUID(),
		ProjectID:   &project.ID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:unlinked",
		DisplayName: "Unlinked",
	}
	require.NoError(t, s.CreateConversation(ctx, unlinkedGroup))
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+unlinkedGroup.ID+"/archive", nil)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "conversation_not_linked")

	// 6. Project reader without chat_post -> 403 chat_post_denied with details.chat_action == "archive".
	rec = doRequestAsUser(t, srv, viewer, http.MethodPost, "/api/v1/conversations/"+genConv.ID+"/archive", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "chat_post_denied")
	assert.Contains(t, rec.Body.String(), `"chat_action":"archive"`)

	// 7. Scoped UAT without inbox:write -> 403 (both DM and group); with inbox:write -> 200.
	doAsUAT := func(projID string, scopes []string, path string) *httptest.ResponseRecorder {
		tok := mintHubConfigToken(t, srv, alice.ID, projectBoundary(projID), scopes...)
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}
	rec = doAsUAT(project.ID, []string{"inbox:read", "agent:read"}, "/api/v1/conversations/"+dmConv.ID+"/archive")
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doAsUAT(project.ID, []string{"inbox:read", "project:read"}, "/api/v1/conversations/"+genConv.ID+"/archive")
	assert.Equal(t, http.StatusForbidden, rec.Code, "group archive with UAT lacking inbox:write must return 403")

	rec = doAsUAT(project.ID, []string{"inbox:write", "agent:read"}, "/api/v1/conversations/"+dmConv.ID+"/archive")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var archResp struct {
		Conversation store.Conversation `json:"conversation"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &archResp))
	require.NotNil(t, archResp.Conversation.ArchivedAt)
	firstArchivedAt := *archResp.Conversation.ArchivedAt

	// Idempotent archive preserves archivedAt.
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+dmConv.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var archResp2 struct {
		Conversation store.Conversation `json:"conversation"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &archResp2))
	require.NotNil(t, archResp2.Conversation.ArchivedAt)
	assert.True(t, archResp2.Conversation.ArchivedAt.Equal(firstArchivedAt))

	// Unarchive DM via UAT with inbox:write -> 200, archivedAt cleared.
	rec = doAsUAT(project.ID, []string{"inbox:write", "agent:read"}, "/api/v1/conversations/"+dmConv.ID+"/unarchive")
	require.Equal(t, http.StatusOK, rec.Code)
	var unarchResp struct {
		Conversation store.Conversation `json:"conversation"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &unarchResp))
	assert.Nil(t, unarchResp.Conversation.ArchivedAt)

	// Verify DM lifecycle events emitted for archived + unarchived.
	dmEvents := eventRec.snapshot()
	var dmActions []string
	for _, e := range dmEvents {
		if e.conversationID == dmConv.ID {
			dmActions = append(dmActions, e.action)
		}
	}
	assert.Contains(t, dmActions, "archived")
	assert.Contains(t, dmActions, "unarchived")

	// 8. Group archive (#general archivable while topicB active; then archiving topicB -> 409 last_thread).
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+genConv.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+convB.ID+"/archive", nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "last_thread")

	// Unarchive #general -> 200, topic events emitted with archivedAt.
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+genConv.ID+"/unarchive", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	topicEvents := eventRec.topicSnapshot()
	var sawTopicArchived, sawTopicUnarchived bool
	for _, te := range topicEvents {
		if te.topic.ID == topicGen.ID && te.action == "archived" {
			sawTopicArchived = true
			assert.NotNil(t, te.topic.ArchivedAt, "topic archived event must carry archivedAt")
		}
		if te.topic.ID == topicGen.ID && te.action == "unarchived" {
			sawTopicUnarchived = true
			assert.Nil(t, te.topic.ArchivedAt)
		}
	}
	assert.True(t, sawTopicArchived)
	assert.True(t, sawTopicUnarchived)
	_ = topicB
}

// TestConversationLifecycle_GroupDelete_AuthzAndLastThread covers design §9
// criteria 6 and 7 for group delete via both the canonical route and the
// refactored legacy topic DELETE route.
func TestConversationLifecycle_GroupDelete_AuthzAndLastThread(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, project, _, _ := setupLifecycleHub(t)

	viewer := &store.User{ID: api.NewUUID(), Email: "viewer-del@test.com", DisplayName: "Viewer", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, s.CreateUser(ctx, viewer))
	createTestUserWithProjectRole(t, s, viewer.ID, viewer.Email, project.ID, store.ProjectRoleViewer)

	topicGen, genConv := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topicB, convB := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "design", alice.ID, false)

	enableConversationLifecycleExperiment(t, srv, true)

	// Reader without project.chat_post -> 403 chat_post_denied with chat_action == "delete".
	rec := doRequestAsUser(t, srv, viewer, http.MethodDelete, "/api/v1/conversations/"+convB.ID, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "chat_post_denied")
	assert.Contains(t, rec.Body.String(), `"chat_action":"delete"`)

	// Archive topicGen (#general) -> only topicB is active.
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+genConv.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Deleting topicB via canonical route -> 409 last_thread (topicGen is archived).
	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/conversations/"+convB.ID, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "last_thread")

	// Deleting topicB via legacy topic route -> also 409 last_thread when experiment is on.
	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/chat/topics/"+topicB.ID, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "last_thread")

	// Unarchive #general, then delete #general via canonical route (topicB is active) -> 204!
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+genConv.ID+"/unarchive", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/conversations/"+genConv.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Deleted #general is gone from GetTopic and GetConversation.
	gotTopic, err := wcs.GetTopic(ctx, topicGen.ID)
	require.NoError(t, err)
	assert.Nil(t, gotTopic)
	_, err = s.GetConversation(ctx, genConv.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Now topicB is the last thread -> deleting via canonical route returns 409 last_thread.
	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/conversations/"+convB.ID, nil)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "last_thread")
}

// TestConversationLifecycle_ListFiltersAndUnreadCounts covers design §9
// criterion 3 and experiment-off list behavior.
func TestConversationLifecycle_ListFiltersAndUnreadCounts(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, project, agent, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	// Seed 2 DMs (1 archived, 1 active) and 2 threads (1 archived, 1 active).
	agent2 := &store.Agent{ID: api.NewUUID(), Slug: "life-bot-2", Name: "Life Bot 2", ProjectID: project.ID, OwnerID: alice.ID}
	require.NoError(t, s.CreateAgent(ctx, agent2))

	dmKeyActive := makeDMKey(agent.ID, alice.ID)
	dmActive := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmKeyActive, "user", alice.ID, "agent", agent.ID)
	dmKeyArch := makeDMKey(agent2.ID, alice.ID)
	dmArch := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmKeyArch, "user", alice.ID, "agent", agent2.ID)

	topicActive, convTopicActive := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topicArch, convTopicArch := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "old-thread", alice.ID, false)

	// Add an unread message to both DMs and both threads BEFORE archiving.
	for _, tc := range []struct {
		convID string
		key    string
		isDM   bool
	}{
		{dmActive.ID, dmKeyActive, true},
		{dmArch.ID, dmKeyArch, true},
		{convTopicActive.ID, topicActive.ID, false},
		{convTopicArch.ID, topicArch.ID, false},
	} {
		msgID := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:             msgID,
			ProjectID:      project.ID,
			ConversationID: tc.convID,
			Channel:        "web",
			ThreadID:       tc.key,
			Sender:         "agent:" + agent.Slug,
			SenderID:       agent.ID,
			Recipient:      "user:" + alice.Email,
			RecipientID:    alice.ID,
			Msg:            "hello unread",
			Type:           "chat",
			CreatedAt:      time.Now().UTC(),
		}))
		if !tc.isDM {
			require.NoError(t, wcs.TouchTopicActivity(ctx, tc.key, msgID))
		}
	}

	// Archive dmArch and topicArch.
	rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+dmArch.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+convTopicArch.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// 1. GET /api/v1/conversations: default excludes archived, only returns archived, include returns all.
	getConvIDs := func(query string) []string {
		r := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/conversations"+query, nil)
		require.Equal(t, http.StatusOK, r.Code, r.Body.String())
		var resp conversationListResponse
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &resp))
		ids := make([]string, 0, len(resp.Conversations))
		for _, c := range resp.Conversations {
			ids = append(ids, c.ID)
		}
		return ids
	}
	defaultIDs := getConvIDs("?include_project_groups=" + project.ID)
	assert.Contains(t, defaultIDs, dmActive.ID)
	assert.Contains(t, defaultIDs, convTopicActive.ID)
	assert.NotContains(t, defaultIDs, dmArch.ID)
	assert.NotContains(t, defaultIDs, convTopicArch.ID)

	onlyIDs := getConvIDs("?include_project_groups=" + project.ID + "&archived=only")
	assert.ElementsMatch(t, []string{dmArch.ID, convTopicArch.ID}, onlyIDs)

	includeIDs := getConvIDs("?include_project_groups=" + project.ID + "&archived=include")
	assert.ElementsMatch(t, []string{dmActive.ID, dmArch.ID, convTopicActive.ID, convTopicArch.ID}, includeIDs)

	// 2. GET /api/v1/chat/dms: default excludes archived; includes conversationId + archivedAt.
	r := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/dms", nil)
	require.Equal(t, http.StatusOK, r.Code)
	var dmList chatDMListResponse
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &dmList))
	require.Len(t, dmList.DMs, 1)
	assert.Equal(t, dmActive.ID, dmList.DMs[0].ConversationID)
	assert.Nil(t, dmList.DMs[0].ArchivedAt)

	r = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/dms?archived=only", nil)
	require.Equal(t, http.StatusOK, r.Code)
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &dmList))
	require.Len(t, dmList.DMs, 1)
	assert.Equal(t, dmArch.ID, dmList.DMs[0].ConversationID)
	assert.NotNil(t, dmList.DMs[0].ArchivedAt)

	// 3. GET /api/v1/chat/spaces/{projectId}/threads: default excludes archived; archived=only includes archivedAt.
	r = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/spaces/"+project.ID+"/threads", nil)
	require.Equal(t, http.StatusOK, r.Code)
	var threadList chatTopicListResponse
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &threadList))
	require.Len(t, threadList.Threads, 1)
	assert.Equal(t, topicActive.ID, threadList.Threads[0].ID)
	assert.Equal(t, convTopicActive.ID, threadList.Threads[0].ConversationID)
	assert.Nil(t, threadList.Threads[0].ArchivedAt)

	r = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/spaces/"+project.ID+"/threads?archived=only", nil)
	require.Equal(t, http.StatusOK, r.Code)
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &threadList))
	require.Len(t, threadList.Threads, 1)
	assert.Equal(t, topicArch.ID, threadList.Threads[0].ID)
	assert.Equal(t, convTopicArch.ID, threadList.Threads[0].ConversationID)
	assert.NotNil(t, threadList.Threads[0].ArchivedAt)

	// 4. GET /api/v1/chat/unread-count: archived DM and archived thread are excluded.
	r = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/unread-count", nil)
	require.Equal(t, http.StatusOK, r.Code, r.Body.String())
	var unread chatUnreadCountResponse
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &unread))
	assert.Equal(t, 1, unread.DMs, "archived DM must be excluded from unread count")
	assert.Equal(t, 1, unread.Threads, "archived thread must be excluded from unread count")
	assert.Equal(t, 2, unread.Conversations)

	// 5. Experiment OFF -> ?archived=only is ignored on all three list endpoints (falls back to exclude).
	enableConversationLifecycleExperiment(t, srv, false)
	offIDs := getConvIDs("?include_project_groups=" + project.ID + "&archived=only")
	assert.Contains(t, offIDs, dmActive.ID)
	assert.NotContains(t, offIDs, dmArch.ID)

	r = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/dms?archived=only", nil)
	require.Equal(t, http.StatusOK, r.Code)
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &dmList))
	require.Len(t, dmList.DMs, 1)
	assert.Equal(t, dmActive.ID, dmList.DMs[0].ConversationID, "experiment off must ignore ?archived=only on /chat/dms")

	r = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/spaces/"+project.ID+"/threads?archived=only", nil)
	require.Equal(t, http.StatusOK, r.Code)
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &threadList))
	require.Len(t, threadList.Threads, 1)
	assert.Equal(t, topicActive.ID, threadList.Threads[0].ID, "experiment off must ignore ?archived=only on space threads")
}

// TestConversationLifecycle_ArchivedThreadRetainedInThreadGroupsAndMigration
// verifies R1: archiving a thread filed in a thread group keeps its folder
// membership visible in threadGroupResponses (with ThreadID and name) and in
// migrateProjectThreadGroups (not skipped as unresolved).
func TestConversationLifecycle_ArchivedThreadRetainedInThreadGroupsAndMigration(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, project, _, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	_, _ = seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topicB, convB := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "design-folder-thread", alice.ID, false)

	// Create a thread group and file topicB into it.
	tg := &store.ThreadGroup{
		ID:            api.NewUUID(),
		ProjectID:     project.ID,
		Name:          "Specs",
		CreatedByKind: "user",
		CreatedBy:     alice.ID,
	}
	require.NoError(t, s.CreateThreadGroup(ctx, tg))
	require.NoError(t, s.SetThreadGroupMember(ctx, tg.ID, convB.ID, alice.ID))

	// Archive topicB.
	rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+convB.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 1. threadGroupResponses must still return the archived thread with its ThreadID and Name.
	groups, err := s.ListThreadGroups(ctx, project.ID)
	require.NoError(t, err)
	resp, err := srv.threadGroupResponses(ctx, project.ID, groups)
	require.NoError(t, err)
	require.Len(t, resp, 1)
	require.Len(t, resp[0].Threads, 1, "archived thread must remain in threadGroupResponses")
	assert.Equal(t, convB.ID, resp[0].Threads[0].ConversationID)
	assert.Equal(t, topicB.ID, resp[0].Threads[0].ThreadID)
	assert.Equal(t, "design-folder-thread", resp[0].Threads[0].Name)

	// 2. migrateProjectThreadGroups must resolve the archived thread rather than skipping it.
	topicC, convC := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "archived-mig-thread", alice.ID, false)
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+convC.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var stats threadGroupMigrationStats
	created, err := srv.migrateProjectThreadGroups(ctx, wcs, project.ID, []tgmUserGroup{
		{
			userID:  alice.ID,
			group:   personalThreadGroup{ID: "legacy-1", Name: "Migrated", ThreadIDs: []string{topicC.ID}},
			name:    "Migrated",
			nameKey: "migrated",
		},
	}, &stats)
	require.NoError(t, err)
	assert.Equal(t, 0, stats.Skipped[tgmSkipUnresolvedThread], "archived thread must not be skipped as unresolved")
	migratedGroupID := created["migrated"]
	require.NotEmpty(t, migratedGroupID)
	migratedGroup, err := s.GetThreadGroup(ctx, migratedGroupID)
	require.NoError(t, err)
	require.Len(t, migratedGroup.Members, 1)
	assert.Equal(t, convC.ID, migratedGroup.Members[0].ConversationID)
}

// TestConversationLifecycle_ClearTopicDefaultAgentClearsArchivedThread
// verifies R2: deleting an agent clears its default_agent (and
// conversations.default_agent_id) even on archived threads.
func TestConversationLifecycle_ClearTopicDefaultAgentClearsArchivedThread(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, project, agent, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	_, _ = seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topicB, convB := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "with-default", alice.ID, false)

	// Assign agent as default agent on topicB and its linked conversation.
	slug := agent.Slug
	agentID := agent.ID
	require.NoError(t, wcs.UpdateTopic(ctx, topicB.ID, TopicUpdate{
		DefaultAgent:   &slug,
		DefaultAgentID: &agentID,
	}))

	// Archive topicB.
	rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+convB.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Clear default agent (as happens on agent deletion).
	srv.ClearTopicDefaultAgent(ctx, agent.ID, agent.Slug, project.ID)

	gotTopic, err := wcs.GetTopic(ctx, topicB.ID)
	require.NoError(t, err)
	require.NotNil(t, gotTopic)
	assert.Empty(t, gotTopic.DefaultAgent, "archived topic default_agent must be cleared")

	gotConv, err := s.GetConversation(ctx, convB.ID)
	require.NoError(t, err)
	assert.Nil(t, gotConv.DefaultAgentID, "archived conversation default_agent_id must be cleared")
}

// TestConversationLifecycle_ExperimentOff_LegacyTopicDeleteNotArchivedAware
// pins design §6 (O3): with hub.conversation_lifecycle OFF, the ungated
// DELETE /api/v1/chat/topics/{id} uses the legacy non-archived-aware count so
// deleting the only non-archived thread succeeds when an archived thread exists,
// and deleting the truly last thread returns the legacy 400 error.
func TestConversationLifecycle_ExperimentOff_LegacyTopicDeleteNotArchivedAware(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, project, _, _ := setupLifecycleHub(t)

	topicGen, genConv := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topicB, _ := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "design", alice.ID, false)

	// Archive #general while experiment is on, then turn experiment OFF.
	enableConversationLifecycleExperiment(t, srv, true)
	rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+genConv.ID+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	enableConversationLifecycleExperiment(t, srv, false)

	// With experiment OFF, deleting topicB succeeds (legacy count sees 2 non-deleted topics).
	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/chat/topics/"+topicB.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Now #general is truly the last non-deleted thread -> legacy 400 validation error.
	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/chat/topics/"+topicGen.ID, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// TestConversationLifecycle_MismatchedTopicLinkReturns409 verifies that if a
// group conversation's external_ref names a webchat_topic whose conversation_id
// points to a different conversation, archive and delete both refuse with
// 409 conversation_not_linked and leave both conversations untouched.
func TestConversationLifecycle_MismatchedTopicLinkReturns409(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, db, alice, _, project, _, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	_, _ = seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topicReal, convReal := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "real-thread", alice.ID, false)

	// Re-point convReal's external_ref so a second live conversation convSpoof
	// can carry topicReal's external_ref while topicReal.conversation_id still
	// points to convReal (not convSpoof).
	_, err := db.ExecContext(ctx, `UPDATE conversations SET external_ref = ? WHERE id = ?`,
		fmt.Sprintf("thread:%s:repointed-real", project.ID), convReal.ID)
	require.NoError(t, err)

	convSpoof := &store.Conversation{
		ID:          api.NewUUID(),
		ProjectID:   &project.ID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: fmt.Sprintf("thread:%s:%s", project.ID, topicReal.ID),
		DisplayName: "Spoof",
	}
	require.NoError(t, s.CreateConversation(ctx, convSpoof))

	// Archive via convSpoof -> 409 conversation_not_linked; neither conv archived.
	rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/conversations/"+convSpoof.ID+"/archive", nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "conversation_not_linked")

	// Delete via convSpoof -> 409 conversation_not_linked; neither conv deleted.
	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/conversations/"+convSpoof.ID, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "conversation_not_linked")

	gotReal, err := s.GetConversation(ctx, convReal.ID)
	require.NoError(t, err)
	assert.Nil(t, gotReal.ArchivedAt)
	gotSpoof, err := s.GetConversation(ctx, convSpoof.ID)
	require.NoError(t, err)
	assert.Nil(t, gotSpoof.ArchivedAt)
}

type racingTopicDeleteWCS struct {
	WebChatStore
	onDelete func(ctx context.Context, topicID string)
	called   bool
}

func (w *racingTopicDeleteWCS) DeleteTopicWithOptions(ctx context.Context, topicID string, opts DeleteTopicOptions) error {
	w.called = true
	if w.onDelete != nil {
		w.onDelete(ctx, topicID)
	}
	return w.WebChatStore.DeleteTopicWithOptions(ctx, topicID, opts)
}

// TestConversationLifecycle_GroupDelete_ConcurrentDeleteRaceReturns404NoEvent
// verifies that when a concurrent delete wins before DeleteTopicWithOptions
// runs, both canonical DELETE /api/v1/conversations/{id} and legacy
// DELETE /api/v1/chat/topics/{id} return 404 with no re-published deleted event.
func TestConversationLifecycle_GroupDelete_ConcurrentDeleteRaceReturns404NoEvent(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, project, _, eventRec := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	_, _ = seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topic1, conv1 := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "race-canonical", alice.ID, false)
	topic2, _ := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "race-legacy", alice.ID, false)

	wrapper := &racingTopicDeleteWCS{
		WebChatStore: wcs,
		onDelete: func(ctx context.Context, topicID string) {
			// Simulate concurrent delete winning before this request's store tx.
			require.NoError(t, wcs.DeleteTopicWithOptions(ctx, topicID, DeleteTopicOptions{ArchivedAware: true}))
		},
	}
	srv.SetWebChatStore(wrapper)

	// 1. Canonical DELETE /api/v1/conversations/{id} -> 404, no deleted event published.
	rec := doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/conversations/"+conv1.ID, nil)
	require.True(t, wrapper.called)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// 2. Legacy DELETE /api/v1/chat/topics/{id} -> 404, no deleted event published.
	wrapper.called = false
	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/chat/topics/"+topic2.ID, nil)
	require.True(t, wrapper.called)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	for _, te := range eventRec.topicSnapshot() {
		assert.NotEqual(t, topic1.ID, te.topic.ID, "lost race must not publish deleted event for canonical route")
		assert.NotEqual(t, topic2.ID, te.topic.ID, "lost race must not publish deleted event for legacy topic route")
	}
}

// TestConversationLifecycle_GroupArchiveAndDelete_PositiveUAT exercises the
// positive UAT path (scoped token holding inbox:write + project:read for the
// project) end to end for both group archive and group delete.
func TestConversationLifecycle_GroupArchiveAndDelete_PositiveUAT(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, project, _, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	_, _ = seedLifecycleTopic(t, ctx, s, wcs, project.ID, "general", alice.ID, true)
	topicB, convB := seedLifecycleTopic(t, ctx, s, wcs, project.ID, "uat-group-target", alice.ID, false)

	tok := mintHubConfigToken(t, srv, alice.ID, projectBoundary(project.ID), "inbox:write", "project:read")
	doWithUAT := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}

	// 1. Archive group conversation via UAT -> 200 with archivedAt populated.
	rec := doWithUAT(http.MethodPost, "/api/v1/conversations/"+convB.ID+"/archive")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var archResp struct {
		Conversation store.Conversation `json:"conversation"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &archResp))
	assert.NotNil(t, archResp.Conversation.ArchivedAt)

	// 2. Delete group conversation via UAT -> 204, both topic and conversation soft-deleted.
	rec = doWithUAT(http.MethodDelete, "/api/v1/conversations/"+convB.ID)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	gotTopic, err := wcs.GetTopic(ctx, topicB.ID)
	require.NoError(t, err)
	assert.Nil(t, gotTopic)
	_, err = s.GetConversation(ctx, convB.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

type failingDMConversationsStore struct {
	store.Store
	fault *storeFaultSwitch
	err   error
}

func (s *failingDMConversationsStore) GetConversationsByExternalRefs(ctx context.Context, surface string, refs []string) (map[string]*store.Conversation, error) {
	if s.fault.Active() {
		return nil, s.err
	}
	return s.Store.GetConversationsByExternalRefs(ctx, surface, refs)
}

func TestConversationLifecycle_ChatDMs_ConversationLookupFault(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, _, agent, _ := setupLifecycleHub(t)

	dmKey := makeDMKey(agent.ID, alice.ID)
	_ = seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmKey, "user", alice.ID, "agent", agent.ID)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *failingDMConversationsStore {
		return &failingDMConversationsStore{
			Store: inner,
			fault: f,
			err:   errors.New("injected conversations lookup failure"),
		}
	})
	fault.Arm()

	// 1. Experiment OFF: degrades to 200 with the DM list (no conversation enrichment).
	enableConversationLifecycleExperiment(t, srv, false)
	rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/dms", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var offResp chatDMListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &offResp))
	require.Len(t, offResp.DMs, 1)
	assert.Equal(t, dmKey, offResp.DMs[0].ConversationKey)
	assert.Empty(t, offResp.DMs[0].ConversationID)
	assert.Nil(t, offResp.DMs[0].ArchivedAt)

	// 2. Experiment ON + ?archived=include: degrades to 200 with the DM list.
	enableConversationLifecycleExperiment(t, srv, true)
	rec = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/dms?archived=include", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var includeResp chatDMListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &includeResp))
	require.Len(t, includeResp.DMs, 1)
	assert.Equal(t, dmKey, includeResp.DMs[0].ConversationKey)
	assert.Empty(t, includeResp.DMs[0].ConversationID)

	// 3. Experiment ON + default (exclude): fails closed with 500.
	rec = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/dms", nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

	// 4. Experiment ON + ?archived=only: fails closed with 500.
	rec = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/dms?archived=only", nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
}
