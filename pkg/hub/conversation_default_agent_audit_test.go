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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

func TestSetDefaultAgent_RecordsAuditAndLiveEventActor(t *testing.T) {
	srv, s, wcs, _ := setupGroupConvTopicTest(t)
	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.events = pub

	ctx := context.Background()
	project, callerAgent, _ := setupConvTestData(t, s)
	grantAgentProjectAccess(t, s, callerAgent.ID, project.ID)

	ch, unsub := pub.Subscribe("project." + project.ID + ".chat.topic")
	defer unsub()

	// Create a topic-linked group conversation.
	createBody := createConversationRequest{
		DisplayName: "audit-default-agent",
		ProjectID:   project.ID,
		Kind:        "group",
	}
	createBytes, _ := json.Marshal(createBody)
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(createBytes))
	createReq.Header.Set("Content-Type", "application/json")
	createReq = createReq.WithContext(agentContextWithScopes(callerAgent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	createRR := httptest.NewRecorder()
	srv.handleCreateConversation(createRR, createReq)
	require.Equal(t, http.StatusCreated, createRR.Code, "body: %s", createRR.Body.String())

	var created conversationResponse
	require.NoError(t, json.Unmarshal(createRR.Body.Bytes(), &created))
	_, topicID, err := messaging.ParseThreadConversationExternalRef(created.ExternalRef)
	require.NoError(t, err)

	// Drain the "created" event.
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for created topic event")
	}

	agentA := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "agent-a",
		Slug:      "agent-a",
		ProjectID: project.ID,
		Phase:     "running",
	}
	agentB := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "agent-b",
		Slug:      "agent-b",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, agentA))
	require.NoError(t, s.CreateAgent(ctx, agentB))

	// 1. Set default agent to agentA via PUT /api/v1/conversations/{id}/default-agent.
	beforeSet := time.Now().UTC().Add(-time.Second)
	putBytes, _ := json.Marshal(setDefaultAgentRequest{AgentID: agentA.ID})
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+created.ID+"/default-agent", bytes.NewReader(putBytes))
	putReq.Header.Set("Content-Type", "application/json")
	putReq = putReq.WithContext(agentContextWithScopes(callerAgent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	putRR := httptest.NewRecorder()
	srv.handleSetDefaultAgent(putRR, putReq, created.ID)
	require.Equal(t, http.StatusOK, putRR.Code, "body: %s", putRR.Body.String())
	afterSet := time.Now().UTC().Add(time.Second)

	// Live event must carry the actor.
	select {
	case evt := <-ch:
		var payload map[string]any
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		require.Equal(t, "updated", payload["action"])
		require.Equal(t, "agent", payload["actorKind"])
		require.Equal(t, callerAgent.ID, payload["actorId"])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for updated topic event")
	}

	// Audit record must exist with actor, timestamp, old/new values.
	recs, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "conversation_default_agent_change",
		TargetType:   "conversation",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, recs, 1)
	require.Equal(t, "agent", recs[0].ActorPrincipalKind)
	require.Equal(t, callerAgent.ID, recs[0].ActorPrincipalID)
	require.False(t, recs[0].Timestamp.IsZero())
	require.True(t, !recs[0].Timestamp.Before(beforeSet) && !recs[0].Timestamp.After(afterSet),
		"timestamp %v outside [%v, %v]", recs[0].Timestamp, beforeSet, afterSet)

	var beforeSummary, afterSummary map[string]string
	require.NoError(t, json.Unmarshal([]byte(recs[0].BeforeSummary), &beforeSummary))
	require.NoError(t, json.Unmarshal([]byte(recs[0].AfterSummary), &afterSummary))
	require.Equal(t, "", beforeSummary["default_agent"])
	require.Equal(t, "", beforeSummary["default_agent_id"])
	require.Equal(t, agentA.Slug, afterSummary["default_agent"])
	require.Equal(t, agentA.ID, afterSummary["default_agent_id"])

	// 2. Change default agent to agentB as a different actor (dev user via doRequest).
	putB := doRequest(t, srv, http.MethodPut, "/api/v1/conversations/"+created.ID+"/default-agent",
		setDefaultAgentRequest{AgentID: agentB.ID})
	require.Equal(t, http.StatusOK, putB.Code, "body: %s", putB.Body.String())

	select {
	case evt := <-ch:
		var payload map[string]any
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		require.Equal(t, "updated", payload["action"])
		require.Equal(t, "dev", payload["actorKind"])
		require.NotEmpty(t, payload["actorId"])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second updated topic event")
	}

	recs, total, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "conversation_default_agent_change",
		TargetType:   "conversation",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 2, total)

	// Reading the default agent behaves identically to before.
	topic, err := wcs.GetTopic(ctx, topicID)
	require.NoError(t, err)
	require.Equal(t, agentB.Slug, topic.DefaultAgent)
	conv, err := s.GetConversation(ctx, created.ID)
	require.NoError(t, err)
	require.NotNil(t, conv.DefaultAgentID)
	require.Equal(t, agentB.ID, *conv.DefaultAgentID)
}

func TestTopicPatchDefaultAgent_RecordsAuditAndLiveEventActor(t *testing.T) {
	srv, s, wcs, _ := setupGroupConvTopicTest(t)
	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.events = pub

	ctx := context.Background()
	project := &store.Project{ID: api.NewUUID(), Name: "audit-patch", Slug: "audit-patch"}
	require.NoError(t, s.CreateProject(ctx, project))

	agentA := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "patch-agent-a",
		Slug:      "patch-agent-a",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, agentA))

	topicID := api.NewUUID()
	convID := api.NewUUID()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: project.ID, Name: "audit-patch-thread",
		ConversationID: convID, CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}))

	ch, unsub := pub.Subscribe("project." + project.ID + ".chat.topic")
	defer unsub()

	// 1. Rename-only PATCH must NOT record a default-agent-change audit.
	newName := "renamed-thread"
	renameRec := doRequest(t, srv, http.MethodPatch, "/api/v1/chat/topics/"+topicID,
		map[string]*string{"name": &newName})
	require.Equal(t, http.StatusOK, renameRec.Code, "body: %s", renameRec.Body.String())
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for rename topic event")
	}

	recs, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "conversation_default_agent_change",
		TargetType:   "conversation",
		TargetID:     convID,
	})
	require.NoError(t, err)
	require.Equal(t, 0, total)
	require.Empty(t, recs)

	// 2. Set defaultAgent via PATCH.
	beforeSet := time.Now().UTC().Add(-time.Second)
	slug := agentA.Slug
	setRec := doRequest(t, srv, http.MethodPatch, "/api/v1/chat/topics/"+topicID,
		map[string]*string{"defaultAgent": &slug})
	require.Equal(t, http.StatusOK, setRec.Code, "body: %s", setRec.Body.String())
	afterSet := time.Now().UTC().Add(time.Second)

	select {
	case evt := <-ch:
		var payload map[string]any
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		require.Equal(t, "updated", payload["action"])
		require.Equal(t, "dev", payload["actorKind"])
		require.NotEmpty(t, payload["actorId"])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for set defaultAgent topic event")
	}

	// 3. No-op PATCH with the same defaultAgent must NOT add another audit row.
	noopRec := doRequest(t, srv, http.MethodPatch, "/api/v1/chat/topics/"+topicID,
		map[string]*string{"defaultAgent": &slug})
	require.Equal(t, http.StatusOK, noopRec.Code, "body: %s", noopRec.Body.String())
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for noop topic event")
	}

	// 4. Clear defaultAgent via PATCH.
	empty := ""
	clearRec := doRequest(t, srv, http.MethodPatch, "/api/v1/chat/topics/"+topicID,
		map[string]*string{"defaultAgent": &empty})
	require.Equal(t, http.StatusOK, clearRec.Code, "body: %s", clearRec.Body.String())

	select {
	case evt := <-ch:
		var payload map[string]any
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		require.Equal(t, "updated", payload["action"])
		require.Equal(t, "dev", payload["actorKind"])
		require.NotEmpty(t, payload["actorId"])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for clear defaultAgent topic event")
	}

	recs, total, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "conversation_default_agent_change",
		TargetType:   "conversation",
		TargetID:     convID,
	})
	require.NoError(t, err)
	require.Equal(t, 2, total, "expected 2 audit rows (set + clear, not rename or no-op)")
	require.Len(t, recs, 2)

	for _, r := range recs {
		require.Equal(t, "dev", r.ActorPrincipalKind)
		require.NotEmpty(t, r.ActorPrincipalID)
		require.False(t, r.Timestamp.IsZero())
		require.True(t, !r.Timestamp.Before(beforeSet), "timestamp %v before %v", r.Timestamp, beforeSet)
	}
	_ = afterSet

	// Verify the clear record's BeforeSummary includes the old default_agent_id
	// (conversations.default_agent_id) in addition to the old default_agent slug.
	var sawClearBeforeID bool
	for _, r := range recs {
		var beforeSum, afterSum map[string]string
		require.NoError(t, json.Unmarshal([]byte(r.BeforeSummary), &beforeSum))
		require.NoError(t, json.Unmarshal([]byte(r.AfterSummary), &afterSum))
		if afterSum["default_agent"] == "" {
			require.Equal(t, agentA.Slug, beforeSum["default_agent"])
			require.Equal(t, agentA.ID, beforeSum["default_agent_id"])
			sawClearBeforeID = true
		}
	}
	require.True(t, sawClearBeforeID, "expected clear audit row with old default_agent_id")

	// Reading default agent after clear returns empty/nil.
	topic, err := wcs.GetTopic(ctx, topicID)
	require.NoError(t, err)
	require.Empty(t, topic.DefaultAgent)
	conv, err := s.GetConversation(ctx, convID)
	require.NoError(t, err)
	require.Nil(t, conv.DefaultAgentID)
}

func TestClearTopicDefaultAgent_RecordsSystemAuditAndLiveEventActor(t *testing.T) {
	srv, s, wcs, _ := setupGroupConvTopicTest(t)
	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.events = pub

	ctx := context.Background()
	project := &store.Project{ID: api.NewUUID(), Name: "audit-delete", Slug: "audit-delete"}
	require.NoError(t, s.CreateProject(ctx, project))

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "delete-audit-agent",
		Slug:      "delete-audit-agent",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	topicID := api.NewUUID()
	convID := api.NewUUID()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: project.ID, Name: "audit-delete-thread",
		DefaultAgent:   agent.Slug,
		ConversationID: convID, CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}))
	agentID := agent.ID
	require.NoError(t, wcs.UpdateTopic(ctx, topicID, TopicUpdate{DefaultAgentID: &agentID}))

	ch, unsub := pub.Subscribe("project." + project.ID + ".chat.topic")
	defer unsub()

	beforeClear := time.Now().UTC().Add(-time.Second)
	// Even if ctx carries a caller identity (e.g. from an HTTP delete request),
	// clear-on-agent-delete must attribute the default-agent change to the
	// system actor.
	clearCtx := contextWithIdentity(ctx, NewAuthenticatedUser("deleter-user", "deleter@example.com", "Deleter", "admin", "web"))
	srv.ClearTopicDefaultAgent(clearCtx, agent.ID, agent.Slug, project.ID)
	afterClear := time.Now().UTC().Add(time.Second)

	// Live event must carry the system actor.
	select {
	case evt := <-ch:
		var payload map[string]any
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		require.Equal(t, "updated", payload["action"])
		require.Equal(t, "system", payload["actorKind"])
		require.Equal(t, "agent_deleted", payload["actorId"])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for clear-on-delete topic event")
	}

	// Audit record must record system actor and time.
	recs, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "conversation_default_agent_change",
		TargetType:   "conversation",
		TargetID:     convID,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, recs, 1)
	require.Equal(t, "system", recs[0].ActorPrincipalKind)
	require.Equal(t, "agent_deleted", recs[0].ActorPrincipalID)
	require.False(t, recs[0].Timestamp.IsZero())
	require.True(t, !recs[0].Timestamp.Before(beforeClear) && !recs[0].Timestamp.After(afterClear),
		"timestamp %v outside [%v, %v]", recs[0].Timestamp, beforeClear, afterClear)

	var beforeSummary, afterSummary map[string]string
	require.NoError(t, json.Unmarshal([]byte(recs[0].BeforeSummary), &beforeSummary))
	require.NoError(t, json.Unmarshal([]byte(recs[0].AfterSummary), &afterSummary))
	require.Equal(t, agent.Slug, beforeSummary["default_agent"])
	require.Equal(t, agent.ID, beforeSummary["default_agent_id"])
	require.Equal(t, "", afterSummary["default_agent"])
	require.Equal(t, "agent_deleted", afterSummary["reason"])

	// Reading default agent after clear returns empty/nil.
	topic, err := wcs.GetTopic(ctx, topicID)
	require.NoError(t, err)
	require.Empty(t, topic.DefaultAgent)
	conv, err := s.GetConversation(ctx, convID)
	require.NoError(t, err)
	require.Nil(t, conv.DefaultAgentID)
}

func TestSetDefaultAgent_ConversationOnly_NoopAndChange(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project, agentA, _ := setupConvTestData(t, s)
	grantAgentProjectAccess(t, s, agentA.ID, project.ID)

	agentB := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "unlinked-agent-b",
		Slug:      "unlinked-agent-b",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, agentB))

	// Create an unlinked group conversation (no webchat_topic row), hitting the
	// topic == nil branch of setGroupDefaultAgent.
	conv := &store.Conversation{
		ID:        api.NewUUID(),
		ProjectID: &project.ID,
		Kind:      "group",
		Surface:   "native",
	}
	require.NoError(t, s.CreateConversation(ctx, conv))

	callerCtx := contextWithIdentity(ctx, NewAuthenticatedUser("u-unlinked", "u@example.com", "U", "member", "web"))

	// 1. First set ("" -> agentA): writes 1 audit row.
	require.NoError(t, srv.setGroupDefaultAgent(callerCtx, conv, agentA))
	recs, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "conversation_default_agent_change",
		TargetType:   "conversation",
		TargetID:     conv.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, recs, 1)
	require.Equal(t, "user", recs[0].ActorPrincipalKind)
	require.Equal(t, "u-unlinked", recs[0].ActorPrincipalID)

	// 2. Re-setting the same agent (agentA -> agentA) must NOT write a second row.
	require.NoError(t, srv.setGroupDefaultAgent(callerCtx, conv, agentA))
	recs, total, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "conversation_default_agent_change",
		TargetType:   "conversation",
		TargetID:     conv.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total, "re-setting the same default agent on an unlinked conversation must be a no-op")
	require.Len(t, recs, 1)

	// 3. Switching to a different agent (agentA -> agentB) writes a second row.
	require.NoError(t, srv.setGroupDefaultAgent(callerCtx, conv, agentB))
	recs, total, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "conversation_default_agent_change",
		TargetType:   "conversation",
		TargetID:     conv.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, recs, 2)

	var sawAB bool
	for _, r := range recs {
		var beforeSum, afterSum map[string]string
		require.NoError(t, json.Unmarshal([]byte(r.BeforeSummary), &beforeSum))
		require.NoError(t, json.Unmarshal([]byte(r.AfterSummary), &afterSum))
		if beforeSum["default_agent_id"] == agentA.ID && afterSum["default_agent_id"] == agentB.ID {
			sawAB = true
		}
	}
	require.True(t, sawAB, "expected audit row recording transition from agentA to agentB")
}
