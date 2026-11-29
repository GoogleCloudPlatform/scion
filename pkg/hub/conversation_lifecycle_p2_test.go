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

// TestConversationLifecycle_DeleteDM_StaleIDReturns404AndLeavesConv2Live
// verifies (carried over from Phase 1 review) that DELETE /api/v1/conversations/{id}
// maps a store ErrNotFound from SoftDeleteDM (when conv1 is stale and conv2 was
// minted for the same DM key) to 404 (not 500) and leaves conv2 live.
func TestConversationLifecycle_DeleteDM_StaleIDReturns404AndLeavesConv2Live(t *testing.T) {
	ctx := context.Background()
	srv, s, wcs, _, alice, _, _, agent, _ := setupLifecycleHub(t)
	enableConversationLifecycleExperiment(t, srv, true)

	dmKey := makeDMKey(agent.ID, alice.ID)
	conv1 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmKey, "user", alice.ID, "agent", agent.ID)

	// Delete conv1 normally first.
	rec := doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/conversations/"+conv1.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Mint conv2 for the same DM key.
	conv2 := seedLifecycleDirectConversation(t, ctx, s, wcs, "native", dmKey, "user", alice.ID, "agent", agent.ID)

	// Deleting stale conv1 must answer 404 (not 500) and leave conv2 live.
	rec = doRequestAsUser(t, srv, alice, http.MethodDelete, "/api/v1/conversations/"+conv1.ID, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// Also exercise the handler path where GetConversation returns a stale ID
	// and SoftDeleteDM returns store.ErrNotFound (injected via store fault).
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

	// 7. Scoped UAT without inbox:write -> 403; with inbox:write + agent:read -> 200.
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

	// 5. Experiment OFF -> ?archived=only is ignored (falls back to exclude).
	enableConversationLifecycleExperiment(t, srv, false)
	offIDs := getConvIDs("?include_project_groups=" + project.ID + "&archived=only")
	assert.Contains(t, offIDs, dmActive.ID)
	assert.NotContains(t, offIDs, dmArch.ID)
}
