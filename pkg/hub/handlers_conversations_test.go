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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// projectReaderAgentContext is an agent caller that can read its project
// (project-read scope and a project role), as the conversation list and
// add-participant require of their callers.
func projectReaderAgentContext(t *testing.T, s store.Store, agentID, projectID string) context.Context {
	t.Helper()
	grantAgentProjectAccess(t, s, agentID, projectID)
	return agentContextWithScopes(agentID, projectID, []AgentTokenScope{ScopeProjectRead})
}

// ---- Tests ----

func TestListConversations_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations", nil)
	req = req.WithContext(projectReaderAgentContext(t, s, agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	var result conversationListResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 1)
	require.Equal(t, 1, result.Total)
	require.False(t, result.Truncated)
	require.Equal(t, conv.ID, result.Conversations[0].ID)
	require.Equal(t, "Test Conversation", result.Conversations[0].DisplayName)
	// Participants are deliberately omitted from list responses (R-2: N+1 fix).
	// Use GET /conversations/{id} for participant details.
	require.Empty(t, result.Conversations[0].Participants)
}

func TestListConversations_WithFilters(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	// Create a second conversation with different surface.
	now := time.Now().UTC()
	conv2 := &store.Conversation{
		ID:             api.NewUUID(),
		ProjectID:      &project.ID,
		Kind:           "group",
		Surface:        "discord",
		DisplayName:    "Discord Thread",
		DriftState:     "active",
		LastActivityAt: now,
		CreatedAt:      now,
	}
	require.NoError(t, s.CreateConversation(context.Background(), conv2))
	addConvParticipant(t, s, conv2.ID, "agent", agent.ID)

	readerCtx := projectReaderAgentContext(t, s, agent.ID, project.ID)

	// Filter by surface=native — should only return the first conversation.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations?surface=native", nil)
	req = req.WithContext(readerCtx)
	rr := httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	var result conversationListResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 1)
	require.Equal(t, 1, result.Total)
	require.False(t, result.Truncated)
	require.Equal(t, conv.ID, result.Conversations[0].ID)

	// Filter by surface=discord — should only return the second conversation.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/conversations?surface=discord", nil)
	req = req.WithContext(readerCtx)
	rr = httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 1)
	require.Equal(t, conv2.ID, result.Conversations[0].ID)
}

func TestListConversations_WithLimit(t *testing.T) {
	srv, s := testServer(t)
	project, agent, _ := setupConvTestData(t, s)

	// Create 3 more conversations (4 total with the one from setup).
	for i := 0; i < 3; i++ {
		now := time.Now().UTC()
		c := &store.Conversation{
			ID:             api.NewUUID(),
			ProjectID:      &project.ID,
			Kind:           "group",
			Surface:        "native",
			DisplayName:    "Conv " + string(rune('A'+i)),
			DriftState:     "active",
			LastActivityAt: now,
			CreatedAt:      now,
		}
		require.NoError(t, s.CreateConversation(context.Background(), c))
		addConvParticipant(t, s, c.ID, "agent", agent.ID)
	}
	// Add agent to the first conv from setup too.
	conv := &store.Conversation{} // dummy; we already know setup created one
	_ = conv
	// We need the original conv ID. Re-read from store.
	convs, err := s.GetConversationsForPrincipal(context.Background(), "agent", agent.ID)
	require.NoError(t, err)
	require.Len(t, convs, 3) // agent was only added to 3 new ones

	readerCtx := projectReaderAgentContext(t, s, agent.ID, project.ID)

	// limit < total: truncated is true, total reflects all matching rows.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations?limit=2", nil)
	req = req.WithContext(readerCtx)
	rr := httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	var result conversationListResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 2)
	require.Equal(t, 3, result.Total)
	require.True(t, result.Truncated)

	// limit == total: not truncated.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/conversations?limit=3", nil)
	req = req.WithContext(readerCtx)
	rr = httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	result = conversationListResponse{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 3)
	require.Equal(t, 3, result.Total)
	require.False(t, result.Truncated)

	// limit > total: not truncated.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/conversations?limit=10", nil)
	req = req.WithContext(readerCtx)
	rr = httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	result = conversationListResponse{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 3)
	require.Equal(t, 3, result.Total)
	require.False(t, result.Truncated)

	// omitted limit (--all): returns all rows, not truncated, and always
	// serializes total and truncated keys in JSON.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/conversations", nil)
	req = req.WithContext(readerCtx)
	rr = httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	result = conversationListResponse{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 3)
	require.Equal(t, 3, result.Total)
	require.False(t, result.Truncated)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &raw))
	require.Contains(t, raw, "total")
	require.Contains(t, raw, "truncated")
}

func TestListConversations_Unauthenticated(t *testing.T) {
	srv, _ := testServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations", nil)
	rr := httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusForbidden, rr.Code)
}

func TestListConversations_MethodNotAllowed(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/conversations", nil)
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusMethodNotAllowed, rr.Code)
}

func TestGetConversation_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleGetConversation(rr, req, conv.ID)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	var result conversationResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, conv.ID, result.ID)
	require.Equal(t, "Test Conversation", result.DisplayName)
	require.Len(t, result.Participants, 1)
	require.Equal(t, "agent", result.Participants[0].PrincipalKind)
	require.Equal(t, agent.ID, result.Participants[0].PrincipalID)
}

func TestGetConversation_NotParticipant(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	// Don't add the agent as a participant.

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleGetConversation(rr, req, conv.ID)

	require.Equal(t, http.StatusForbidden, rr.Code)
}

func TestGetConversation_NotFound(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/nonexistent-id", nil)
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleGetConversation(rr, req, "nonexistent-id")

	require.Equal(t, http.StatusNotFound, rr.Code)
}

func TestConvListMessages_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// Create a test message in the conversation.
	recipientID := api.NewUUID()
	msg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "agent:" + agent.Name,
		SenderID:       agent.ID,
		Recipient:      "user:test@example.com",
		RecipientID:    recipientID,
		Msg:            "Hello from conversation",
		Type:           "instruction",
		ConversationID: conv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(context.Background(), msg))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages", nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleConvListMessages(rr, req, conv.ID)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	var result store.ListResult[store.Message]
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Items, 1)
	require.Equal(t, "Hello from conversation", result.Items[0].Msg)
}

func TestConvListMessages_NotParticipant(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	// Don't add the agent as a participant.

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages", nil)
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleConvListMessages(rr, req, conv.ID)

	require.Equal(t, http.StatusForbidden, rr.Code)
}

func TestGetConversationMessage_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	msg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "agent:" + agent.Name,
		SenderID:       agent.ID,
		Recipient:      "user:test@example.com",
		RecipientID:    api.NewUUID(),
		Msg:            "A specific message",
		Type:           "instruction",
		ConversationID: conv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(context.Background(), msg))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages/"+msg.ID, nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleConversationRoutes(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	var result store.Message
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, msg.ID, result.ID)
	require.Equal(t, msg.ConversationID, result.ConversationID)
	require.Equal(t, msg.Msg, result.Msg)
}

func TestGetConversationMessage_DMAuth(t *testing.T) {
	srv, s := testServer(t)
	project, agentA, _ := setupConvTestData(t, s)
	agentB := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "get-message-dm-agent-b",
		Slug:      "get-message-dm-agent-b",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(context.Background(), agentB))

	conv := setupDMConversation(t, s, agentA.ID, agentB.ID)
	require.NoError(t, s.RemoveParticipant(context.Background(), conv.ID, "agent", agentA.ID))

	msg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agentB.ID,
		Sender:         "agent:" + agentB.Name,
		SenderID:       agentB.ID,
		Recipient:      "agent:" + agentA.Name,
		RecipientID:    agentA.ID,
		Msg:            "DM message after leaving",
		Type:           "instruction",
		ConversationID: conv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(context.Background(), msg))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages/"+msg.ID, nil)
	req = req.WithContext(agentContext(agentA.ID, project.ID))
	rr := httptest.NewRecorder()
	srv.handleGetConversationMessage(rr, req, conv.ID, msg.ID)

	require.Equal(t, http.StatusOK, rr.Code,
		"canonical DM participant should retain message access after leaving; body: %s", rr.Body.String())
}

func TestGetConversationMessage_NotParticipant(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)

	msg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "agent:" + agent.Name,
		SenderID:       agent.ID,
		Recipient:      "user:test@example.com",
		RecipientID:    api.NewUUID(),
		Msg:            "Private message",
		Type:           "instruction",
		ConversationID: conv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(context.Background(), msg))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages/"+msg.ID, nil)
	req = req.WithContext(agentContext(agent.ID, project.ID))
	rr := httptest.NewRecorder()
	srv.handleGetConversationMessage(rr, req, conv.ID, msg.ID)

	require.Equal(t, http.StatusForbidden, rr.Code)
}

func TestGetConversationMessage_WrongConversation(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	otherConv := &store.Conversation{
		ID:             api.NewUUID(),
		ProjectID:      &project.ID,
		Kind:           "group",
		Surface:        "native",
		DisplayName:    "Other Conversation",
		DriftState:     "active",
		LastActivityAt: time.Now().UTC(),
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateConversation(context.Background(), otherConv))
	msg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "agent:" + agent.Name,
		SenderID:       agent.ID,
		Recipient:      "user:test@example.com",
		RecipientID:    api.NewUUID(),
		Msg:            "Message from another conversation",
		Type:           "instruction",
		ConversationID: otherConv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(context.Background(), msg))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages/"+msg.ID, nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleGetConversationMessage(rr, req, conv.ID, msg.ID)

	require.Equal(t, http.StatusNotFound, rr.Code)
}

func TestGetConversationMessage_NotFound(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	messageID := api.NewUUID()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages/"+messageID, nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleGetConversationMessage(rr, req, conv.ID, messageID)

	require.Equal(t, http.StatusNotFound, rr.Code)
}

func TestGetConversationMessage_MethodNotAllowed(t *testing.T) {
	srv, _ := testServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/conversation-id/messages/message-id", nil)
	rr := httptest.NewRecorder()

	srv.handleGetConversationMessage(rr, req, "conversation-id", "message-id")

	require.Equal(t, http.StatusMethodNotAllowed, rr.Code)
}

func TestConvListMessages_WithPagination(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// Create multiple messages.
	recipientID := api.NewUUID()
	for i := 0; i < 5; i++ {
		msg := &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      project.ID,
			AgentID:        agent.ID,
			Sender:         "agent:" + agent.Name,
			SenderID:       agent.ID,
			Recipient:      "user:test@example.com",
			RecipientID:    recipientID,
			Msg:            "Message " + string(rune('A'+i)),
			Type:           "instruction",
			ConversationID: conv.ID,
			CreatedAt:      time.Now().UTC(),
		}
		require.NoError(t, s.CreateMessage(context.Background(), msg))
	}

	// Request with limit=2.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages?limit=2", nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleConvListMessages(rr, req, conv.ID)

	require.Equal(t, http.StatusOK, rr.Code)
	var result store.ListResult[store.Message]
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Items, 2)
}

func TestConvListMessages_ExcludesMentionFanout(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	user := &store.User{
		ID:          api.NewUUID(),
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        "member",
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, user))
	userID := user.ID
	grantUserProjectAccess(t, s, userID, project.ID)
	addConvParticipant(t, s, conv.ID, "user", userID)

	bystanderID := api.NewUUID()
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	primary1 := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "user:alice@example.com",
		SenderID:       userID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            "Post 1 @bystander",
		Type:           messages.TypeInstruction,
		ConversationID: conv.ID,
		CreatedAt:      base,
	}
	mention1 := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        bystanderID,
		Sender:         "user:alice@example.com",
		SenderID:       userID,
		Recipient:      "agent:bystander",
		RecipientID:    bystanderID,
		Msg:            "Post 1 @bystander",
		Type:           messages.TypeMention,
		FanoutCopy:     true,
		ConversationID: conv.ID,
		CreatedAt:      base.Add(10 * time.Millisecond),
	}
	primary2 := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "conv:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            "Post 2 @bystander",
		Type:           messages.TypeInstruction,
		ConversationID: conv.ID,
		CreatedAt:      base.Add(time.Second),
	}
	mention2a := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        bystanderID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "agent:bystander",
		RecipientID:    bystanderID,
		Msg:            "Post 2 @bystander",
		Type:           messages.TypeMention,
		FanoutCopy:     true,
		ConversationID: conv.ID,
		CreatedAt:      base.Add(time.Second + 10*time.Millisecond),
	}
	mention2b := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            "Post 2 @bystander",
		Type:           messages.TypeMention,
		FanoutCopy:     true,
		ConversationID: conv.ID,
		CreatedAt:      base.Add(time.Second + 20*time.Millisecond),
	}
	primary3 := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "user:alice@example.com",
		SenderID:       userID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            "Post 3 reply",
		Type:           messages.TypeReply,
		ConversationID: conv.ID,
		CreatedAt:      base.Add(2 * time.Second),
	}
	reactionNotice := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "user:alice@example.com",
		SenderID:       userID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            "reaction notice",
		Type:           messages.TypeReactionNotice,
		ConversationID: conv.ID,
		CreatedAt:      base.Add(3 * time.Second),
	}
	for _, m := range []*store.Message{primary1, mention1, primary2, mention2a, mention2b, primary3, reactionNotice} {
		require.NoError(t, s.CreateMessage(ctx, m))
	}

	wantOrder := []string{primary3.ID, primary2.ID, primary1.ID}
	agentCtx := projectReaderAgentContext(t, s, agent.ID, project.ID)
	humanCtx := contextWithIdentity(ctx, NewAuthenticatedUser(userID, "alice@example.com", "Alice", "member", "web"))

	t.Run("agent_caller", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages", nil).WithContext(agentCtx)
		rr := httptest.NewRecorder()
		srv.handleConvListMessages(rr, req, conv.ID)

		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		var result store.ListResult[store.Message]
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
		require.Equal(t, 3, result.TotalCount)
		require.Len(t, result.Items, 3)
		gotIDs := []string{result.Items[0].ID, result.Items[1].ID, result.Items[2].ID}
		require.Equal(t, wantOrder, gotIDs)
	})

	t.Run("human_caller", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages", nil).WithContext(humanCtx)
		rr := httptest.NewRecorder()
		srv.handleConvListMessages(rr, req, conv.ID)

		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		var result store.ListResult[store.Message]
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
		require.Equal(t, 3, result.TotalCount)
		require.Len(t, result.Items, 3)
		gotIDs := []string{result.Items[0].ID, result.Items[1].ID, result.Items[2].ID}
		require.Equal(t, wantOrder, gotIDs)
	})

	t.Run("pagination_and_total_count", func(t *testing.T) {
		req1 := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages?limit=2", nil).WithContext(agentCtx)
		rr1 := httptest.NewRecorder()
		srv.handleConvListMessages(rr1, req1, conv.ID)

		require.Equal(t, http.StatusOK, rr1.Code, "body: %s", rr1.Body.String())
		var page1 store.ListResult[store.Message]
		require.NoError(t, json.Unmarshal(rr1.Body.Bytes(), &page1))
		require.Equal(t, 3, page1.TotalCount)
		require.Len(t, page1.Items, 2)
		require.NotEmpty(t, page1.NextCursor)

		req2 := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages?limit=2&cursor="+page1.NextCursor, nil).WithContext(agentCtx)
		rr2 := httptest.NewRecorder()
		srv.handleConvListMessages(rr2, req2, conv.ID)

		require.Equal(t, http.StatusOK, rr2.Code, "body: %s", rr2.Body.String())
		var page2 store.ListResult[store.Message]
		require.NoError(t, json.Unmarshal(rr2.Body.Bytes(), &page2))
		require.Equal(t, 3, page2.TotalCount)
		require.Len(t, page2.Items, 1)
		require.Empty(t, page2.NextCursor)

		gotIDs := []string{page1.Items[0].ID, page1.Items[1].ID, page2.Items[0].ID}
		require.Equal(t, wantOrder, gotIDs)
	})
}

func TestGetConversationMessage_MentionRowStillReadableByID(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	mentionMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "user:alice@example.com",
		SenderID:       api.NewUUID(),
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		Msg:            "Mentioned copy",
		Type:           messages.TypeMention,
		FanoutCopy:     true,
		ConversationID: conv.ID,
		CreatedAt:      time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC),
	}
	require.NoError(t, s.CreateMessage(ctx, mentionMsg))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages/"+mentionMsg.ID, nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleConversationRoutes(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	var result store.Message
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, mentionMsg.ID, result.ID)
	require.Equal(t, messages.TypeMention, result.Type)
	require.Equal(t, mentionMsg.Msg, result.Msg)
}

func TestConvListMessages_RealProducerMentionVisibility(t *testing.T) {
	listConv := func(t *testing.T, srv *Server, ctx context.Context, convID string, query string) store.ListResult[store.Message] {
		t.Helper()
		url := "/api/v1/conversations/" + convID + "/messages"
		if query != "" {
			url += "?" + query
		}
		req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx)
		rr := httptest.NewRecorder()
		srv.handleConvListMessages(rr, req, convID)
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		var res store.ListResult[store.Message]
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &res))
		return res
	}

	t.Run("dm_fallback_mention_visible", func(t *testing.T) {
		srv, s, project, sender, target, bystander, _, dispatcher := mentionFanoutSetup(t)
		ctx := context.Background()

		results := srv.fanOutAgentMentions(ctx, agentMentionFanoutInput{
			Sender:          sender,
			SenderIdent:     GetAgentIdentityFromContext(agentCtx(ctx, sender)),
			Primary:         target,
			Msg:             "please review @" + bystander.Slug,
			Type:            messages.TypeInstruction,
			ParentMessageID: api.NewUUID(),
		})
		require.Len(t, results, 1)
		require.Equal(t, "delivered", results[0].Status)

		got := dispatchesTo(dispatcher, bystander.ID)
		require.Len(t, got, 1)
		convID := got[0].StructuredMessage.ConversationID
		require.NotEmpty(t, convID)

		conv, err := s.GetConversation(ctx, convID)
		require.NoError(t, err)
		require.Equal(t, "direct", conv.Kind)

		bctx := projectReaderAgentContext(t, s, bystander.ID, project.ID)
		res := listConv(t, srv, bctx, convID, "")
		require.Equal(t, 1, res.TotalCount)
		require.Len(t, res.Items, 1)
		require.Equal(t, messages.TypeMention, res.Items[0].Type)
		require.Contains(t, res.Items[0].Msg, "please review")
	})

	t.Run("dm_fallback_deferred_reincarnating_target", func(t *testing.T) {
		srv, s, project, sender, target, bystander, _, dispatcher := mentionFanoutSetup(t)
		ctx := context.Background()

		bystander.ReincarnationState = store.ReincarnationStateStopping
		require.NoError(t, s.UpdateAgent(ctx, bystander))

		results := srv.fanOutAgentMentions(ctx, agentMentionFanoutInput{
			Sender:          sender,
			SenderIdent:     GetAgentIdentityFromContext(agentCtx(ctx, sender)),
			Primary:         target,
			Msg:             "deferred catch-up for @" + bystander.Slug,
			Type:            messages.TypeInstruction,
			ParentMessageID: api.NewUUID(),
		})
		require.Len(t, results, 1)
		require.Equal(t, "delivered", results[0].Status)
		require.Empty(t, dispatchesTo(dispatcher, bystander.ID), "reincarnating target must not be dispatched")

		dmConv, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, srv.messageLog, "agent", sender.ID, "agent", bystander.ID)
		require.NoError(t, err)

		bctx := projectReaderAgentContext(t, s, bystander.ID, project.ID)
		res := listConv(t, srv, bctx, dmConv.ConversationID, "")
		require.Equal(t, 1, res.TotalCount)
		require.Len(t, res.Items, 1)
		require.Equal(t, messages.TypeMention, res.Items[0].Type)
		require.Equal(t, store.MessageDispatchDeferred, res.Items[0].DispatchState)
		require.Contains(t, res.Items[0].Msg, "deferred catch-up")
	})

	t.Run("group_fanout_excluded_with_stable_count_and_cursors", func(t *testing.T) {
		srv, s, project, sender, _, bystander, _, _ := mentionFanoutSetup(t)
		ctx := context.Background()

		user := &store.User{
			ID:          api.NewUUID(),
			Email:       "reader@example.com",
			DisplayName: "Reader",
			Role:        "member",
			Status:      "active",
		}
		require.NoError(t, s.CreateUser(ctx, user))
		grantUserProjectAccess(t, s, user.ID, project.ID)

		groupConv := &store.Conversation{
			ID:          api.NewUUID(),
			Surface:     "native",
			Kind:        "group",
			ExternalRef: "native:topic:" + project.ID,
			ProjectID:   &project.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", bystander.ID)
		addConvParticipant(t, s, groupConv.ID, "user", user.ID)

		parentConvRes := &messaging.ConversationResult{
			ConversationID: groupConv.ID,
			Surface:        groupConv.Surface,
			Kind:           groupConv.Kind,
			ExternalRef:    groupConv.ExternalRef,
		}

		base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		primary1 := &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      project.ID,
			AgentID:        sender.ID,
			Sender:         "agent:" + sender.Slug,
			SenderID:       sender.ID,
			Recipient:      "conv:" + groupConv.ID,
			RecipientID:    groupConv.ID,
			Msg:            "group post 1 @" + bystander.Slug,
			Type:           messages.TypeInstruction,
			ConversationID: groupConv.ID,
			CreatedAt:      base,
		}
		require.NoError(t, s.CreateMessage(ctx, primary1))
		res1 := srv.fanOutAgentMentions(ctx, agentMentionFanoutInput{
			Sender:             sender,
			SenderIdent:        GetAgentIdentityFromContext(agentCtx(ctx, sender)),
			Msg:                primary1.Msg,
			Type:               messages.TypeInstruction,
			ParentMessageID:    primary1.ID,
			PrimaryPersisted:   true,
			ParentConv:         parentConvRes,
			ParentConvVerified: true,
		})
		require.Len(t, res1, 1)
		require.Equal(t, "delivered", res1[0].Status)

		primary2 := &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      project.ID,
			AgentID:        sender.ID,
			Sender:         "agent:" + sender.Slug,
			SenderID:       sender.ID,
			Recipient:      "conv:" + groupConv.ID,
			RecipientID:    groupConv.ID,
			Msg:            "group post 2 @" + bystander.Slug,
			Type:           messages.TypeInstruction,
			ConversationID: groupConv.ID,
			CreatedAt:      base.Add(time.Second),
		}
		require.NoError(t, s.CreateMessage(ctx, primary2))
		res2 := srv.fanOutAgentMentions(ctx, agentMentionFanoutInput{
			Sender:             sender,
			SenderIdent:        GetAgentIdentityFromContext(agentCtx(ctx, sender)),
			Msg:                primary2.Msg,
			Type:               messages.TypeInstruction,
			ParentMessageID:    primary2.ID,
			PrimaryPersisted:   true,
			ParentConv:         parentConvRes,
			ParentConvVerified: true,
		})
		require.Len(t, res2, 1)
		require.Equal(t, "delivered", res2[0].Status)

		// Verify raw store has 4 rows (2 primaries + 2 fan-out copies).
		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: groupConv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Equal(t, 4, raw.TotalCount)

		// Agent caller sees only the 2 primaries, with stable cursor paging.
		bctx := projectReaderAgentContext(t, s, bystander.ID, project.ID)
		p1 := listConv(t, srv, bctx, groupConv.ID, "limit=1")
		require.Equal(t, 2, p1.TotalCount)
		require.Len(t, p1.Items, 1)
		require.Equal(t, primary2.ID, p1.Items[0].ID)
		require.NotEmpty(t, p1.NextCursor)

		p2 := listConv(t, srv, bctx, groupConv.ID, "limit=1&cursor="+p1.NextCursor)
		require.Equal(t, 2, p2.TotalCount)
		require.Len(t, p2.Items, 1)
		require.Equal(t, primary1.ID, p2.Items[0].ID)
		require.Empty(t, p2.NextCursor)

		// Human caller sees the same 2 primaries.
		hctx := contextWithIdentity(ctx, NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, "member", "web"))
		hres := listConv(t, srv, hctx, groupConv.ID, "")
		require.Equal(t, 2, hres.TotalCount)
		require.Len(t, hres.Items, 2)
		require.Equal(t, []string{primary2.ID, primary1.ID}, []string{hres.Items[0].ID, hres.Items[1].ID})
	})

	setupWebChatFixtures := func(t *testing.T) (*Server, store.Store, *store.Project, *store.Agent, *store.Agent, *store.Agent, UserIdentity) {
		t.Helper()
		srv, s := testServer(t)
		ctx := context.Background()
		seedRoleDefinitions(ctx, s)
		srv.SetDispatcher(&recordingDispatcher{})

		project := &store.Project{ID: api.NewUUID(), Slug: "chat-8303", Name: "chat-8303"}
		require.NoError(t, s.CreateProject(ctx, project))

		shell := &store.Agent{
			ID:            api.NewUUID(),
			Slug:          "ops-shell",
			Name:          "ops-shell",
			ProjectID:     project.ID,
			Phase:         string(state.PhaseRunning),
			HarnessConfig: config.ShellHarnessConfigName,
		}
		agentA := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "chat-agent-a",
			Name:      "chat-agent-a",
			ProjectID: project.ID,
			Phase:     string(state.PhaseRunning),
		}
		agentB := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "chat-agent-b",
			Name:      "chat-agent-b",
			ProjectID: project.ID,
			Phase:     string(state.PhaseRunning),
		}
		for _, a := range []*store.Agent{shell, agentA, agentB} {
			require.NoError(t, s.CreateAgent(ctx, a))
		}

		userID := api.NewUUID()
		owner := NewAuthenticatedUser(userID, "owner@test.com", "Owner", "member", "web")
		require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: "owner@test.com", DisplayName: "Owner"}))
		ensureHubMembership(ctx, s, userID)
		srv.seedProjectCreatorMembership(ctx, project)
		require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, project.ID, userID))
		return srv, s, project, shell, agentA, agentB, owner
	}

	t.Run("shell_primary_group_post_listed_once", func(t *testing.T) {
		srv, s, project, shell, agentA, agentB, owner := setupWebChatFixtures(t)
		ctx := context.Background()
		octx := contextWithIdentity(ctx, owner)
		base := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)

		// Single non-shell agent after shell primary: [shell, agentA]
		rr1 := httptest.NewRecorder()
		msgID1 := writeChatSendOutcome(rr1)(srv.sendAgentRouted(octx, "topic:"+project.ID, project.ID, owner,
			"hello @ops-shell @chat-agent-a", "owner@test.com", []*store.Agent{shell, agentA}, nil, nil, nil, base, "", nil, chatSendOptions{}))
		require.NotEmpty(t, msgID1, "send1 failed: %d %s", rr1.Code, rr1.Body.String())

		// Multiple non-shell agents after shell primary: [shell, agentA, agentB]
		rr2 := httptest.NewRecorder()
		msgID2 := writeChatSendOutcome(rr2)(srv.sendAgentRouted(octx, "topic:"+project.ID, project.ID, owner,
			"hello @ops-shell @chat-agent-a @chat-agent-b", "owner@test.com", []*store.Agent{shell, agentA, agentB}, nil, nil, nil, base.Add(time.Second), "", nil, chatSendOptions{}))
		require.NotEmpty(t, msgID2, "send2 failed: %d %s", rr2.Code, rr2.Body.String())

		row1, err := s.GetMessage(ctx, msgID1)
		require.NoError(t, err)
		require.Equal(t, messages.TypeMention, row1.Type)
		require.False(t, row1.FanoutCopy)
		require.NotEmpty(t, row1.ConversationID)

		// Raw store has 3 non-system rows: promoted primary1 + promoted primary2 + fan-out copy for agentB.
		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: row1.ConversationID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		nonSystem := func(items []store.Message) []store.Message {
			out := make([]store.Message, 0, len(items))
			for _, m := range items {
				if m.Type != messages.TypeSystem {
					out = append(out, m)
				}
			}
			return out
		}
		require.Len(t, nonSystem(raw.Items), 3)

		// Human caller sees each post exactly once (2 non-system items, not 0 and not 3).
		hres := listConv(t, srv, octx, row1.ConversationID, "")
		hItems := nonSystem(hres.Items)
		require.Len(t, hItems, 2)
		require.Equal(t, []string{msgID2, msgID1}, []string{hItems[0].ID, hItems[1].ID})

		// Agent caller sees the same 2 posts.
		actx := projectReaderAgentContext(t, s, agentA.ID, project.ID)
		ares := listConv(t, srv, actx, row1.ConversationID, "")
		aItems := nonSystem(ares.Items)
		require.Len(t, aItems, 2)
		require.Equal(t, []string{msgID2, msgID1}, []string{aItems[0].ID, aItems[1].ID})
	})

	t.Run("web_user_agent_dm_with_other_agent_mention_listed_once", func(t *testing.T) {
		srv, s, project, _, agentA, agentB, owner := setupWebChatFixtures(t)
		ctx := context.Background()
		octx := contextWithIdentity(ctx, owner)
		dmKey, err := messages.DMConversationKey("user", owner.ID(), "agent", agentA.ID)
		require.NoError(t, err)

		rr := httptest.NewRecorder()
		msgID := writeChatSendOutcome(rr)(srv.sendAgentRouted(octx, dmKey, project.ID, owner,
			"hey @chat-agent-a looping in @chat-agent-b", "owner@test.com", []*store.Agent{agentA, agentB}, nil, nil, nil, time.Now(), "", nil, chatSendOptions{}))
		require.NotEmpty(t, msgID, "send failed: %d %s", rr.Code, rr.Body.String())

		primary, err := s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		require.NotEmpty(t, primary.ConversationID)
		require.False(t, primary.FanoutCopy)

		// Raw store has 1 row in the primary DM conversation; agentB's mention copy
		// now routes into its own user<->agentB 1:1 DM (ptone/scion#9451) rather
		// than being stored inside user<->agentA's private DM.
		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: primary.ConversationID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Equal(t, 1, raw.TotalCount)

		// Human caller sees the message once.
		hres := listConv(t, srv, octx, primary.ConversationID, "")
		require.Equal(t, 1, hres.TotalCount)
		require.Len(t, hres.Items, 1)
		require.Equal(t, msgID, hres.Items[0].ID)

		// Primary agent caller sees the message once.
		actx := projectReaderAgentContext(t, s, agentA.ID, project.ID)
		ares := listConv(t, srv, actx, primary.ConversationID, "")
		require.Equal(t, 1, ares.TotalCount)
		require.Len(t, ares.Items, 1)
		require.Equal(t, msgID, ares.Items[0].ID)

		// Mentioned agent B's copy landed as a sole-copy mention in its own DM.
		dmBKey, err := messages.DMConversationKey("user", owner.ID(), "agent", agentB.ID)
		require.NoError(t, err)
		convB, err := s.GetConversationByExternalRef(ctx, "native", dmBKey)
		require.NoError(t, err)
		require.NotEqual(t, primary.ConversationID, convB.ID)
		bctx := projectReaderAgentContext(t, s, agentB.ID, project.ID)
		bres := listConv(t, srv, bctx, convB.ID, "")
		require.Equal(t, 1, bres.TotalCount)
		require.Len(t, bres.Items, 1)
		require.Equal(t, messages.TypeMention, bres.Items[0].Type)
	})

	t.Run("group_fanout_unpersisted_primary_stays_visible", func(t *testing.T) {
		srv, s, project, sender, _, bystander, _, _ := mentionFanoutSetup(t)
		ctx := context.Background()

		groupConv := &store.Conversation{
			ID:          api.NewUUID(),
			Surface:     "native",
			Kind:        "group",
			ExternalRef: "native:topic:unpersisted-" + project.ID,
			ProjectID:   &project.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", bystander.ID)

		parentConvRes := &messaging.ConversationResult{
			ConversationID: groupConv.ID,
			Surface:        groupConv.Surface,
			Kind:           groupConv.Kind,
			ExternalRef:    groupConv.ExternalRef,
		}

		// Primary was NOT persisted (PrimaryPersisted=false): the mention copy
		// must fail open (FanoutCopy=false) so it stays visible.
		res := srv.fanOutAgentMentions(ctx, agentMentionFanoutInput{
			Sender:             sender,
			SenderIdent:        GetAgentIdentityFromContext(agentCtx(ctx, sender)),
			Msg:                "unpersisted primary @" + bystander.Slug,
			Type:               messages.TypeInstruction,
			ParentMessageID:    api.NewUUID(),
			PrimaryPersisted:   false,
			ParentConv:         parentConvRes,
			ParentConvVerified: true,
		})
		require.Len(t, res, 1)
		require.Equal(t, "delivered", res[0].Status)

		bctx := projectReaderAgentContext(t, s, bystander.ID, project.ID)
		got := listConv(t, srv, bctx, groupConv.ID, "")
		require.Equal(t, 1, got.TotalCount)
		require.Len(t, got.Items, 1)
		require.False(t, got.Items[0].FanoutCopy)
		require.Equal(t, messages.TypeMention, got.Items[0].Type)
	})

	t.Run("outbound_broker_group_mention_and_default_wake_listed_once", func(t *testing.T) {
		srv, s, project, sender, _, bystander, _, dispatcher := mentionFanoutSetup(t)
		ctx := context.Background()
		wireWebBrokerForMentionTests(t, srv, s, project.ID, dispatcher)

		groupConv := &store.Conversation{
			ID:             api.NewUUID(),
			Surface:        "native",
			Kind:           "group",
			ExternalRef:    "",
			ProjectID:      &project.ID,
			DefaultAgentID: &bystander.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", bystander.ID)

		postOutbound := func(bodyText string) {
			t.Helper()
			payload, err := json.Marshal(OutboundMessageRequest{
				ConversationRef: "conv:" + groupConv.ID,
				Msg:             bodyText,
				Type:            messages.TypeInstruction,
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+sender.ID+"/outbound-message", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(agentCtx(ctx, sender))
			rr := httptest.NewRecorder()
			srv.handleAgentOutboundMessage(rr, req, sender.ID)
			require.Equal(t, http.StatusOK, rr.Code, "outbound failed: %s", rr.Body.String())
		}

		// Post 1: explicit @mention on deliveryUserBroker (persisted synchronously
		// via storeOutboundBeforeBroker before copy fan-out).
		postOutbound("hello group @" + bystander.Slug)

		// Post 2: no @mention, triggers wakeGroupDefaultAgent.
		postOutbound("group status update for default agent")

		// Raw store has 4 rows: 2 primaries + 1 mention copy + 1 default-agent copy.
		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: groupConv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Equal(t, 4, raw.TotalCount)

		// Listing sees only the 2 primaries.
		bctx := projectReaderAgentContext(t, s, bystander.ID, project.ID)
		got := listConv(t, srv, bctx, groupConv.ID, "")
		require.Equal(t, 2, got.TotalCount)
		require.Len(t, got.Items, 2)
		for _, item := range got.Items {
			require.False(t, item.FanoutCopy)
		}
	})

	t.Run("outbound_broker_primary_persist_failure_writes_no_orphan_copy", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnCreateMessage: func(_ context.Context, _ *store.Message) error {
					return errors.New("injected primary write failure")
				},
			}
		})
		ctx := context.Background()
		seedRoleDefinitions(ctx, s)
		dispatcher := &recordingDispatcher{}
		srv.SetDispatcher(dispatcher)

		project := &store.Project{ID: api.NewUUID(), Slug: "outbound-fail-8303", Name: "outbound-fail-8303"}
		require.NoError(t, s.CreateProject(ctx, project))
		sender := &store.Agent{ID: api.NewUUID(), Slug: "out-sender", Name: "out-sender", ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1}
		bystander := &store.Agent{ID: api.NewUUID(), Slug: "out-bystander", Name: "out-bystander", ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1}
		require.NoError(t, s.CreateAgent(ctx, sender))
		require.NoError(t, s.CreateAgent(ctx, bystander))
		wireWebBrokerForMentionTests(t, srv, s, project.ID, dispatcher)

		groupConv := &store.Conversation{
			ID:          api.NewUUID(),
			Surface:     "native",
			Kind:        "group",
			ExternalRef: "",
			ProjectID:   &project.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", bystander.ID)

		fault.Arm()
		payload, err := json.Marshal(OutboundMessageRequest{
			ConversationRef: "conv:" + groupConv.ID,
			Msg:             "should fail @" + bystander.Slug,
			Type:            messages.TypeInstruction,
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+sender.ID+"/outbound-message", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(agentCtx(ctx, sender))
		rr := httptest.NewRecorder()
		srv.handleAgentOutboundMessage(rr, req, sender.ID)
		require.Equal(t, http.StatusInternalServerError, rr.Code)
		require.Contains(t, rr.Body.String(), "Failed to persist message")

		// Neither primary nor orphaned fan-out copy should exist.
		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: groupConv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Equal(t, 0, raw.TotalCount)
	})

	t.Run("web_send_agent_routed_empty_key_separate_dm_visible", func(t *testing.T) {
		srv, s, project, _, agentA, agentB, owner := setupWebChatFixtures(t)
		ctx := context.Background()
		octx := contextWithIdentity(ctx, owner)

		// With key == "", sendAgentRouted resolves separate user<->agent DM
		// conversations for the primary (agentA) and the mention (agentB).
		// The mention copy lands in a different conversation from the primary,
		// so FanoutCopy must remain false and the copy must stay listed.
		rr := httptest.NewRecorder()
		msgID := writeChatSendOutcome(rr)(srv.sendAgentRouted(octx, "", project.ID, owner,
			"direct ping @chat-agent-a and @chat-agent-b", "owner@test.com", []*store.Agent{agentA, agentB}, nil, nil, nil, time.Now(), "", nil, chatSendOptions{}))
		require.NotEmpty(t, msgID, "send failed: %d %s", rr.Code, rr.Body.String())

		primary, err := s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		require.NotEmpty(t, primary.ConversationID)

		dmB, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, srv.messageLog, "user", owner.ID(), "agent", agentB.ID)
		require.NoError(t, err)
		require.NotEqual(t, primary.ConversationID, dmB.ConversationID)

		bctx := projectReaderAgentContext(t, s, agentB.ID, project.ID)
		bres := listConv(t, srv, bctx, dmB.ConversationID, "")
		require.Equal(t, 1, bres.TotalCount)
		require.Len(t, bres.Items, 1)
		require.Equal(t, messages.TypeMention, bres.Items[0].Type)
		require.False(t, bres.Items[0].FanoutCopy)
	})

	t.Run("broker_inbound_legacy_mention_without_primary_visible", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		seedRoleDefinitions(ctx, s)

		user := &store.User{ID: api.NewUUID(), Email: "legacy-in@example.com", DisplayName: "Legacy", Role: store.UserRoleMember, Status: "active", Created: time.Now()}
		require.NoError(t, s.CreateUser(ctx, user))
		ensureHubMembership(ctx, s, user.ID)
		project := &store.Project{ID: api.NewUUID(), Slug: "legacy-in-8303", Name: "legacy-in-8303", OwnerID: user.ID, CreatedBy: user.ID, Created: time.Now(), Updated: time.Now()}
		require.NoError(t, s.CreateProject(ctx, project))
		srv.seedProjectCreatorMembership(ctx, project)
		require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, project.ID, user.ID))

		mk := func(slug string) *store.Agent {
			a := &store.Agent{ID: api.NewUUID(), Slug: slug, Name: slug, ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1, Created: time.Now(), Updated: time.Now()}
			require.NoError(t, s.CreateAgent(ctx, a))
			return a
		}
		primary := mk("legacy-primary")
		mentioned := mk("legacy-mentioned")

		disp := &def135Dispatcher{}
		srv.SetDispatcher(disp)

		postLegacy := func(surface, extRef string, agent *store.Agent, typ string) int {
			var msg *messages.StructuredMessage
			if typ == messages.TypeMention {
				msg = messages.NewMention("user:"+user.Email, "agent:"+agent.Slug, "hello @legacy-mentioned see this", "agent:"+primary.Slug)
			} else {
				msg = &messages.StructuredMessage{Version: messages.Version, Sender: "user:" + user.Email, Recipient: "agent:" + agent.Slug, Msg: "hello @legacy-mentioned see this", Type: typ}
			}
			msg.Timestamp = time.Now().UTC().Format(time.RFC3339)
			msg.Channel = surface
			payload := inboundMessageRequest{
				Topic:       "scion.project." + project.ID + ".agent." + agent.Slug + ".messages",
				Surface:     surface,
				ExternalRef: extRef,
				LegacyRef:   extRef,
				Message:     msg,
			}
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/broker/inbound", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(contextWithBrokerIdentity(req.Context(), testPluginBrokerIdentity(t, srv, surface)))
			rec := httptest.NewRecorder()
			srv.mux.ServeHTTP(rec, req)
			return rec.Code
		}

		// Case (a): Discord primary dispatch fails (502), mention succeeds (200).
		disp.returnErr = errors.New("runtime unreachable")
		require.NotEqual(t, http.StatusOK, postLegacy("discord", "123456789012345678", primary, messages.TypeInstruction))
		disp.returnErr = nil
		require.Equal(t, http.StatusOK, postLegacy("discord", "123456789012345678", mentioned, messages.TypeMention))

		// Case (b): Telegram forum topic with no default agent (body-mention-only).
		require.Equal(t, http.StatusOK, postLegacy("telegram", "tg-chat:999:topic:42", mentioned, messages.TypeMention))

		raw, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: project.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		var nonSystemRaw []store.Message
		for _, m := range raw.Items {
			if m.Type != messages.TypeSystem {
				nonSystemRaw = append(nonSystemRaw, m)
			}
		}
		require.Len(t, nonSystemRaw, 2)

		uctx := contextWithIdentity(ctx, NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, "member", "cli"))
		for _, row := range nonSystemRaw {
			require.False(t, row.FanoutCopy, "legacy /broker/inbound must fail open (surface=%s)", row.Channel)
			res := listConv(t, srv, uctx, row.ConversationID, "")
			var visible []store.Message
			for _, m := range res.Items {
				if m.Type != messages.TypeSystem {
					visible = append(visible, m)
				}
			}
			require.Len(t, visible, 1)
			require.Equal(t, row.ID, visible[0].ID)
		}
	})

	t.Run("broker_inbound_routed_group_secondary_excluded_stable_count", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		seedRoleDefinitions(ctx, s)
		srv.SetDispatcher(&recordingDispatcher{})

		user := &store.User{ID: api.NewUUID(), Email: "routed-grp@example.com", DisplayName: "RoutedGrp", Role: store.UserRoleMember, Status: "active", Created: time.Now()}
		require.NoError(t, s.CreateUser(ctx, user))
		ensureHubMembership(ctx, s, user.ID)
		project := &store.Project{ID: api.NewUUID(), Slug: "routed-grp-8303", Name: "routed-grp-8303", OwnerID: user.ID, CreatedBy: user.ID, Created: time.Now(), Updated: time.Now()}
		require.NoError(t, s.CreateProject(ctx, project))
		srv.seedProjectCreatorMembership(ctx, project)
		require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, project.ID, user.ID))

		primary := &store.Agent{ID: api.NewUUID(), Slug: "routed-primary", Name: "routed-primary", ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1}
		secondary := &store.Agent{ID: api.NewUUID(), Slug: "routed-secondary", Name: "routed-secondary", ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1}
		require.NoError(t, s.CreateAgent(ctx, primary))
		require.NoError(t, s.CreateAgent(ctx, secondary))

		payload, err := json.Marshal(routedInboundRequest{
			ProjectID:    project.ID,
			DefaultAgent: primary.Slug,
			Surface:      "discord",
			ExternalRef:  "223456789012345678",
			LegacyRef:    "223456789012345678",
			Message: &messages.StructuredMessage{
				Version:   messages.Version,
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Channel:   "discord",
				Sender:    "user:" + user.Email,
				SenderID:  user.ID,
				Msg:       "check this @routed-secondary",
				Type:      messages.TypeInstruction,
			},
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/broker/inbound/routed", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), testPluginBrokerIdentity(t, srv, "discord")))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		var routedResp routedInboundResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &routedResp))
		require.True(t, routedResp.Delivered)
		require.Len(t, routedResp.Results, 2)

		primaryRow, err := s.GetMessage(ctx, routedResp.Results[0].MessageID)
		require.NoError(t, err)
		secondaryRow, err := s.GetMessage(ctx, routedResp.Results[1].MessageID)
		require.NoError(t, err)
		require.Equal(t, primaryRow.ConversationID, secondaryRow.ConversationID)
		require.False(t, primaryRow.FanoutCopy)
		require.True(t, secondaryRow.FanoutCopy)

		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: primaryRow.ConversationID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		var nonSystemRaw int
		for _, m := range raw.Items {
			if m.Type != messages.TypeSystem {
				nonSystemRaw++
			}
		}
		require.Equal(t, 2, nonSystemRaw)

		uctx := contextWithIdentity(ctx, NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, "member", "cli"))
		got := listConv(t, srv, uctx, primaryRow.ConversationID, "")
		var visible []store.Message
		for _, m := range got.Items {
			if m.Type != messages.TypeSystem {
				visible = append(visible, m)
			}
		}
		require.Len(t, visible, 1)
		require.Equal(t, primaryRow.ID, visible[0].ID)
	})

	t.Run("broker_inbound_routed_phase5_dm_secondary_visible", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		seedRoleDefinitions(ctx, s)
		srv.SetDispatcher(&recordingDispatcher{})

		user := &store.User{ID: api.NewUUID(), Email: "routed-dm@example.com", DisplayName: "RoutedDM", Role: store.UserRoleMember, Status: "active", Created: time.Now()}
		require.NoError(t, s.CreateUser(ctx, user))
		ensureHubMembership(ctx, s, user.ID)
		project := &store.Project{ID: api.NewUUID(), Slug: "routed-dm-8303", Name: "routed-dm-8303", OwnerID: user.ID, CreatedBy: user.ID, Created: time.Now(), Updated: time.Now()}
		require.NoError(t, s.CreateProject(ctx, project))
		srv.seedProjectCreatorMembership(ctx, project)
		require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, project.ID, user.ID))

		primary := &store.Agent{ID: api.NewUUID(), Slug: "dm-primary", Name: "dm-primary", ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1}
		secondary := &store.Agent{ID: api.NewUUID(), Slug: "dm-secondary", Name: "dm-secondary", ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1}
		require.NoError(t, s.CreateAgent(ctx, primary))
		require.NoError(t, s.CreateAgent(ctx, secondary))

		// Surface set with empty ExternalRef -> Phase-5 DM resolution puts
		// primary and secondary in distinct user<->agent DM conversations.
		payload, err := json.Marshal(routedInboundRequest{
			ProjectID:    project.ID,
			DefaultAgent: primary.Slug,
			Surface:      "slack",
			Message: &messages.StructuredMessage{
				Version:   messages.Version,
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Channel:   "slack",
				Sender:    "user:" + user.Email,
				SenderID:  user.ID,
				Msg:       "ping @dm-secondary",
				Type:      messages.TypeInstruction,
			},
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/broker/inbound/routed", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), testPluginBrokerIdentity(t, srv, "slack")))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		var routedResp routedInboundResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &routedResp))
		require.True(t, routedResp.Delivered)
		require.Len(t, routedResp.Results, 2)

		primaryRow, err := s.GetMessage(ctx, routedResp.Results[0].MessageID)
		require.NoError(t, err)
		secondaryRow, err := s.GetMessage(ctx, routedResp.Results[1].MessageID)
		require.NoError(t, err)
		require.NotEqual(t, primaryRow.ConversationID, secondaryRow.ConversationID)
		require.False(t, secondaryRow.FanoutCopy)

		uctx := contextWithIdentity(ctx, NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, "member", "cli"))
		got := listConv(t, srv, uctx, secondaryRow.ConversationID, "")
		var visible []store.Message
		for _, m := range got.Items {
			if m.Type != messages.TypeSystem {
				visible = append(visible, m)
			}
		}
		require.Len(t, visible, 1)
		require.Equal(t, secondaryRow.ID, visible[0].ID)
	})

	t.Run("broker_inbound_routed_primary_persist_failure_secondary_visible", func(t *testing.T) {
		var createCalls atomic.Int32
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnCreateMessage: func(ctx context.Context, msg *store.Message) error {
					// Fail only the primary's CreateMessage (first call); let
					// the secondary's CreateMessage succeed.
					if createCalls.Add(1) == 1 {
						return errors.New("injected primary persist failure")
					}
					return inner.CreateMessage(ctx, msg)
				},
			}
		})
		ctx := context.Background()
		seedRoleDefinitions(ctx, s)
		srv.SetDispatcher(&recordingDispatcher{})

		user := &store.User{ID: api.NewUUID(), Email: "routed-fail@example.com", DisplayName: "RoutedFail", Role: store.UserRoleMember, Status: "active", Created: time.Now()}
		require.NoError(t, s.CreateUser(ctx, user))
		ensureHubMembership(ctx, s, user.ID)
		project := &store.Project{ID: api.NewUUID(), Slug: "routed-fail-8303", Name: "routed-fail-8303", OwnerID: user.ID, CreatedBy: user.ID, Created: time.Now(), Updated: time.Now()}
		require.NoError(t, s.CreateProject(ctx, project))
		srv.seedProjectCreatorMembership(ctx, project)
		require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, project.ID, user.ID))

		primary := &store.Agent{ID: api.NewUUID(), Slug: "rf-primary", Name: "rf-primary", ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1}
		secondary := &store.Agent{ID: api.NewUUID(), Slug: "rf-secondary", Name: "rf-secondary", ProjectID: project.ID, Phase: string(state.PhaseRunning), MessageMode: store.MessageModeProject, StateVersion: 1}
		require.NoError(t, s.CreateAgent(ctx, primary))
		require.NoError(t, s.CreateAgent(ctx, secondary))

		fault.Arm()
		payload, err := json.Marshal(routedInboundRequest{
			ProjectID:    project.ID,
			DefaultAgent: primary.Slug,
			Surface:      "discord",
			ExternalRef:  "323456789012345678",
			LegacyRef:    "323456789012345678",
			Message: &messages.StructuredMessage{
				Version:   messages.Version,
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Channel:   "discord",
				Sender:    "user:" + user.Email,
				SenderID:  user.ID,
				Msg:       "persist warn @rf-secondary",
				Type:      messages.TypeInstruction,
			},
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/broker/inbound/routed", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), testPluginBrokerIdentity(t, srv, "discord")))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		var routedResp routedInboundResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &routedResp))
		require.True(t, routedResp.Delivered)
		require.Len(t, routedResp.Results, 2)
		require.NotEmpty(t, routedResp.Results[0].PersistenceWarning, "primary should have PersistenceWarning")
		require.Empty(t, routedResp.Results[1].PersistenceWarning, "secondary should persist")

		secondaryRow, err := s.GetMessage(ctx, routedResp.Results[1].MessageID)
		require.NoError(t, err)
		require.False(t, secondaryRow.FanoutCopy, "secondary must fail open when primary persist failed")

		uctx := contextWithIdentity(ctx, NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, "member", "cli"))
		got := listConv(t, srv, uctx, secondaryRow.ConversationID, "")
		var visible []store.Message
		for _, m := range got.Items {
			if m.Type != messages.TypeSystem {
				visible = append(visible, m)
			}
		}
		require.Len(t, visible, 1)
		require.Equal(t, secondaryRow.ID, visible[0].ID)
	})

	t.Run("persisted_primary_dm_fallback_copy_visible", func(t *testing.T) {
		srv, s, project, sender, _, bystander, _, dispatcher := mentionFanoutSetup(t)
		ctx := context.Background()

		groupConv := &store.Conversation{
			ID:          api.NewUUID(),
			Surface:     "native",
			Kind:        "group",
			ExternalRef: "native:topic:r3a-" + project.ID,
			ProjectID:   &project.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)

		primary := &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      project.ID,
			AgentID:        sender.ID,
			Sender:         "agent:" + sender.Slug,
			SenderID:       sender.ID,
			Recipient:      "conv:" + groupConv.ID,
			RecipientID:    groupConv.ID,
			Msg:            "persisted primary dm fallback @" + bystander.Slug,
			Type:           messages.TypeInstruction,
			ConversationID: groupConv.ID,
			CreatedAt:      time.Now(),
		}
		require.NoError(t, s.CreateMessage(ctx, primary))

		// Primary IS persisted in a group conversation (PrimaryPersisted=true),
		// but the parent group is not eligible for an in-group copy
		// (ParentConvVerified=false; in production also a cross-project group or
		// a failed groupConversationBelongsToProject lookup, which fails closed
		// to a DM). The copy lands in the sender<->bystander DM where it is the
		// only row, so registerAfter is false and it must stay listed.
		res := srv.fanOutAgentMentions(ctx, agentMentionFanoutInput{
			Sender:           sender,
			SenderIdent:      GetAgentIdentityFromContext(agentCtx(ctx, sender)),
			Msg:              primary.Msg,
			Type:             messages.TypeInstruction,
			ParentMessageID:  primary.ID,
			PrimaryPersisted: true,
			ParentConv: &messaging.ConversationResult{
				ConversationID: groupConv.ID,
				Surface:        groupConv.Surface,
				Kind:           groupConv.Kind,
				ExternalRef:    groupConv.ExternalRef,
			},
			ParentConvVerified: false,
		})
		require.Len(t, res, 1)
		require.Equal(t, "delivered", res[0].Status)

		got := dispatchesTo(dispatcher, bystander.ID)
		require.Len(t, got, 1)
		convID := got[0].StructuredMessage.ConversationID
		require.NotEqual(t, groupConv.ID, convID)

		conv, err := s.GetConversation(ctx, convID)
		require.NoError(t, err)
		require.Equal(t, "direct", conv.Kind)

		bctx := projectReaderAgentContext(t, s, bystander.ID, project.ID)
		lr := listConv(t, srv, bctx, convID, "")
		require.Len(t, lr.Items, 1, "the DM copy is the only row in %s; it must be listed (total=%d)", convID, lr.TotalCount)
		require.Equal(t, 1, lr.TotalCount)
	})

	t.Run("agent_group_post_mention_listed_once", func(t *testing.T) {
		srv, s, project, sender, target, bystander, _, dispatcher := mentionFanoutSetup(t)
		ctx := context.Background()

		groupConv := &store.Conversation{
			ID:          api.NewUUID(),
			Surface:     "native",
			Kind:        "group",
			ExternalRef: "native:topic:r3b-" + project.ID,
			ProjectID:   &project.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", target.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", bystander.ID)

		sm := &messages.StructuredMessage{
			Version:        messages.Version,
			Timestamp:      time.Now().UTC().Format(time.RFC3339),
			Type:           messages.TypeInstruction,
			Sender:         "agent:" + sender.Slug,
			SenderID:       sender.ID,
			Recipient:      "agent:" + target.Slug,
			RecipientID:    target.ID,
			Msg:            "agent group post @" + bystander.Slug,
			ConversationID: groupConv.ID,
		}
		body, err := json.Marshal(MessageRequest{StructuredMessage: sm})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+target.ID+"/message", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(agentCtx(req.Context(), sender))
		rr := httptest.NewRecorder()
		srv.handleAgentMessage(rr, req, target.ID)
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

		require.Len(t, dispatchesTo(dispatcher, bystander.ID), 1)

		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: groupConv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Equal(t, 2, raw.TotalCount, "primary + copy in the group")

		bctx := projectReaderAgentContext(t, s, bystander.ID, project.ID)
		res := listConv(t, srv, bctx, groupConv.ID, "")
		require.Equal(t, 1, res.TotalCount)
		require.Len(t, res.Items, 1)
		require.NotEqual(t, messages.TypeMention, res.Items[0].Type)
	})

	t.Run("outbound_direct_group_mention_listed_once", func(t *testing.T) {
		srv, s, project, sender, _, bystander, _, dispatcher := mentionFanoutSetup(t)
		ctx := context.Background()

		if old := srv.GetMessageBrokerProxy(); old != nil {
			old.Stop()
			srv.SetMessageBrokerProxy(nil)
		}

		groupConv := &store.Conversation{
			ID:        api.NewUUID(),
			Surface:   "native",
			Kind:      "group",
			ProjectID: &project.ID,
		}
		require.NoError(t, s.CreateConversation(ctx, groupConv))
		addConvParticipant(t, s, groupConv.ID, "agent", sender.ID)
		addConvParticipant(t, s, groupConv.ID, "agent", bystander.ID)

		payload, err := json.Marshal(OutboundMessageRequest{
			ConversationRef: "conv:" + groupConv.ID,
			Msg:             "outbound direct hello @" + bystander.Slug,
			Type:            messages.TypeInstruction,
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+sender.ID+"/outbound-message", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(agentCtx(ctx, sender))
		rr := httptest.NewRecorder()
		srv.handleAgentOutboundMessage(rr, req, sender.ID)
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

		require.Len(t, dispatchesTo(dispatcher, bystander.ID), 1)

		raw, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: groupConv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Equal(t, 2, raw.TotalCount)

		bctx := projectReaderAgentContext(t, s, bystander.ID, project.ID)
		res := listConv(t, srv, bctx, groupConv.ID, "")
		require.Equal(t, 1, res.TotalCount)
		require.Len(t, res.Items, 1)
	})
}

func TestCreateConversation_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	wireSharedWebChatStore(t, srv, s)
	project, agent, _ := setupConvTestData(t, s)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	body := createConversationRequest{
		DisplayName: "New Discussion",
		ProjectID:   project.ID,
		Kind:        "group",
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleCreateConversation(rr, req)

	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())

	var result conversationResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, "New Discussion", result.DisplayName)
	require.Equal(t, "group", result.Kind)
	require.Equal(t, "native", result.Surface)
	require.NotEmpty(t, result.ID)
	// Caller should be auto-added as participant.
	require.Len(t, result.Participants, 1)
	require.Equal(t, "agent", result.Participants[0].PrincipalKind)
	require.Equal(t, agent.ID, result.Participants[0].PrincipalID)
}

func TestCreateConversation_MissingName(t *testing.T) {
	srv, s := testServer(t)
	_, agent, _ := setupConvTestData(t, s)

	body := createConversationRequest{Kind: "group"}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(agent.ID, ""))
	rr := httptest.NewRecorder()
	srv.handleCreateConversation(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestCreateConversation_DefaultsToGroup(t *testing.T) {
	srv, s := testServer(t)
	wireSharedWebChatStore(t, srv, s)
	project, agent, _ := setupConvTestData(t, s)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// projectId comes from the agent's own token (§3.2 step 2), not the body —
	// this test is about kind defaulting, not project resolution.
	body := createConversationRequest{DisplayName: "No Kind Specified"}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleCreateConversation(rr, req)

	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())

	var result conversationResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, "group", result.Kind)
}

func TestSetDefaultAgent_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// Create a second agent to set as the default (must exist in the store per N-1 validation).
	newAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "new-default-agent",
		Slug:      "new-default-agent",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(context.Background(), newAgent))

	body := setDefaultAgentRequest{AgentID: newAgent.ID}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, conv.ID)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	// Verify the default agent was set.
	ctx := context.Background()
	updated, err := s.GetConversation(ctx, conv.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.DefaultAgentID)
	require.Equal(t, newAgent.ID, *updated.DefaultAgentID)
}

// TestSetDefaultAgent_NoProjectAccess is review round 1 finding #8: renamed
// from TestSetDefaultAgent_NotParticipant. It still passes, but for a
// different reason since Phase 3 — the gate is project membership
// (authorizeGroupConversationAccess), not the participant table, so a
// caller with no role binding on the conversation's project is denied
// regardless of whether it is a participant.
func TestSetDefaultAgent_NoProjectAccess(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	// Don't grant the agent project access (and don't add it as a
	// participant either — that table no longer gates this endpoint).

	body := setDefaultAgentRequest{AgentID: api.NewUUID()}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, conv.ID)

	require.Equal(t, http.StatusForbidden, rr.Code)
}

func TestSetDefaultAgent_MissingAgentID(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	body := setDefaultAgentRequest{} // empty agent ID
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, conv.ID)

	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestConversationRoutes_MethodNotAllowed(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// GET on get conversation endpoint works.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleGetConversation(rr, req, conv.ID)
	require.Equal(t, http.StatusOK, rr.Code)

	// DELETE on get conversation is not allowed.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/conversations/"+conv.ID, nil)
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr = httptest.NewRecorder()
	srv.handleGetConversation(rr, req, conv.ID)
	require.Equal(t, http.StatusMethodNotAllowed, rr.Code)

	// POST on messages endpoint is not allowed (read-only).
	req = httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", nil)
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr = httptest.NewRecorder()
	srv.handleConvListMessages(rr, req, conv.ID)
	require.Equal(t, http.StatusMethodNotAllowed, rr.Code)
}

func TestListConversations_AsUser(t *testing.T) {
	srv, s := testServer(t)
	project, _, conv := setupConvTestData(t, s)

	// Create a user who can read the project and add them as participant.
	userID := api.NewUUID()
	require.NoError(t, s.CreateUser(context.Background(), &store.User{
		ID: userID, Email: "testuser@example.com", DisplayName: "Test User", Role: "member", Status: "active",
	}))
	grantUserProjectAccess(t, s, userID, project.ID)
	addConvParticipant(t, s, conv.ID, "user", userID)

	// Use user identity directly
	userCtx := contextWithIdentity(context.Background(),
		NewAuthenticatedUser(userID, "testuser@example.com", "Test User", "user", "web"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations", nil)
	req = req.WithContext(userCtx)
	rr := httptest.NewRecorder()
	srv.handleListConversations(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	var result conversationListResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 1)
	require.Equal(t, 1, result.Total)
	require.False(t, result.Truncated)
	require.Equal(t, conv.ID, result.Conversations[0].ID)
}

// ---- Validation tests (N-1, N-2) ----

func TestSetDefaultAgent_AgentNotFound(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// Use a non-existent agent ID.
	body := setDefaultAgentRequest{AgentID: api.NewUUID()}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, conv.ID)

	// Review round 1 finding #7: conv is project-scoped, so this now
	// resolves through validateDefaultAgent (DEF-31, the single source of
	// truth also used by the topic PATCH and thread-create writers), which
	// reports every resolution failure — not found, wrong project, or
	// soft-deleted — as one 400, not a 404.
	require.Equal(t, http.StatusBadRequest, rr.Code)
}

// TestSetDefaultAgent_TooLongAgentID_MessageNamesAgentIdField is review
// round 4 finding #1: validateDefaultAgent now takes a field parameter
// instead of the handler string-editing its "defaultAgent"-worded message
// with strings.Replace. Pins both halves of that contract for the
// too-long-identifier case: 400, and a message containing "agentId" and
// "too long" (not the validator's internal "defaultAgent" wording).
func TestSetDefaultAgent_TooLongAgentID_MessageNamesAgentIdField(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	body := setDefaultAgentRequest{AgentID: strings.Repeat("a", 201)}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, conv.ID)

	require.Equal(t, http.StatusBadRequest, rr.Code, "body: %s", rr.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	require.Contains(t, errResp.Error.Message, "agentId")
	require.Contains(t, errResp.Error.Message, "too long")
}

// TestSetDefaultAgent_NotFound_MessageNamesAgentIdField is review round 4
// finding #1's second pinned case: a nonexistent agentId on a
// project-scoped group must produce a message naming "agentId", not
// validateDefaultAgent's internal "defaultAgent" wording.
func TestSetDefaultAgent_NotFound_MessageNamesAgentIdField(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	body := setDefaultAgentRequest{AgentID: api.NewUUID()}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, conv.ID)

	require.Equal(t, http.StatusBadRequest, rr.Code, "body: %s", rr.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	require.Contains(t, errResp.Error.Message, "agentId")
	require.NotContains(t, errResp.Error.Message, "defaultAgent")
}

// TestSetDefaultAgent_SoftDeletedAgentRejected is review round 1 finding #7:
// a soft-deleted agent must not be set as a group's default agent — it
// would drive web routing after ClearTopicDefaultAgent has already run for
// it, since ClearTopicDefaultAgent only fires on the deletion event itself.
func TestSetDefaultAgent_SoftDeletedAgentRejected(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	deletedAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "soft-deleted-agent",
		Slug:      "soft-deleted-agent",
		ProjectID: project.ID,
		Phase:     "terminated",
		DeletedAt: time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(context.Background(), deletedAgent))

	body := setDefaultAgentRequest{AgentID: deletedAgent.ID}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, conv.ID)

	require.Equal(t, http.StatusBadRequest, rr.Code,
		"a soft-deleted agent must be rejected; body: %s", rr.Body.String())
}

// TestSetDefaultAgent_ProjectlessGroup_AgentNotFound_ReturnsValidationError is
// review round 3 finding #3: pin the round-2 #6 behavior for the *projectless*
// branch of handleSetDefaultAgent (conv.ProjectID == nil, a legacy group with
// no validateDefaultAgent to delegate to) — a nonexistent agentId must come
// back as 400 validation_error, not 404. Round-2 #6 fixed the status code;
// round-3 #4 then split this branch further so only store.ErrNotFound and
// soft-delete map to 400, with any other store error going to 500 instead.
// This test's mutation coverage is for the not-found case specifically:
// reverting the round-2 #6 fix (mapping ErrNotFound to NotFound(w, ...)
// instead of ValidationError) makes this fail, without touching the
// project-scoped tests above.
func TestSetDefaultAgent_ProjectlessGroup_AgentNotFound_ReturnsValidationError(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	now := time.Now().UTC()
	legacyConv := &store.Conversation{
		ID:             api.NewUUID(),
		Kind:           "group",
		Surface:        "native",
		DisplayName:    "Legacy Projectless Group",
		DriftState:     "active",
		LastActivityAt: now,
		CreatedAt:      now,
	}
	require.NoError(t, s.CreateConversation(ctx, legacyConv))

	project := &store.Project{ID: api.NewUUID(), Name: "phase3-legacy-def-agent-project", Slug: "phase3-legacy-def-agent-project"}
	require.NoError(t, s.CreateProject(ctx, project))

	participant := &store.Agent{
		ID: api.NewUUID(), Name: "phase3-legacy-def-agent-participant", Slug: "phase3-legacy-def-agent-participant",
		ProjectID: project.ID, Phase: "running",
	}
	require.NoError(t, s.CreateAgent(ctx, participant))
	addConvParticipant(t, s, legacyConv.ID, "agent", participant.ID)

	body := setDefaultAgentRequest{AgentID: api.NewUUID()} // non-existent agent
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+legacyConv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(participant.ID, project.ID))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, legacyConv.ID)

	require.Equal(t, http.StatusBadRequest, rr.Code,
		"a nonexistent agentId on a projectless group must be a validation error, not a 404; body: %s", rr.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	require.Equal(t, ErrCodeValidationError, errResp.Error.Code)
}

// nilAgentStore wraps a real store and forces GetAgent to return (nil, nil)
// for one specific ID. No real store.Store implementation does this — a
// successful lookup always returns a non-nil agent — but the handler must
// not rely on that invariant when err == nil.
type nilAgentStore struct {
	store.Store
	nilForID string
}

func (s *nilAgentStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	if id == s.nilForID {
		return nil, nil
	}
	return s.Store.GetAgent(ctx, id)
}

// TestSetDefaultAgent_ProjectlessGroup_NilAgentNoPanic is the upstream
// review fix for GoogleCloudPlatform/scion#1864 (gemini-code-assist,
// medium): handleSetDefaultAgent's projectless branch dereferenced
// agent.DeletedAt right after a nil-error GetAgent call, assuming err == nil
// implies agent != nil — a nil, nil result would panic instead of reporting
// not-found. Forces exactly that response via nilAgentStore and asserts a
// clean 400 validation_error, not a panic.
func TestSetDefaultAgent_ProjectlessGroup_NilAgentNoPanic(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	now := time.Now().UTC()
	legacyConv := &store.Conversation{
		ID:             api.NewUUID(),
		Kind:           "group",
		Surface:        "native",
		DisplayName:    "Legacy Projectless Group Nil Agent",
		DriftState:     "active",
		LastActivityAt: now,
		CreatedAt:      now,
	}
	require.NoError(t, s.CreateConversation(ctx, legacyConv))

	project := &store.Project{ID: api.NewUUID(), Name: "phase3-legacy-nil-agent-project", Slug: "phase3-legacy-nil-agent-project"}
	require.NoError(t, s.CreateProject(ctx, project))

	participant := &store.Agent{
		ID: api.NewUUID(), Name: "phase3-legacy-nil-agent-participant", Slug: "phase3-legacy-nil-agent-participant",
		ProjectID: project.ID, Phase: "running",
	}
	require.NoError(t, s.CreateAgent(ctx, participant))
	addConvParticipant(t, s, legacyConv.ID, "agent", participant.ID)

	nilForID := api.NewUUID()
	srv.store = &nilAgentStore{Store: s, nilForID: nilForID}

	body := setDefaultAgentRequest{AgentID: nilForID}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+legacyConv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(participant.ID, project.ID))
	rr := httptest.NewRecorder()

	require.NotPanics(t, func() {
		srv.handleSetDefaultAgent(rr, req, legacyConv.ID)
	})

	require.Equal(t, http.StatusBadRequest, rr.Code,
		"a nil agent from GetAgent must be reported as not-found, not panic; body: %s", rr.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	require.Equal(t, ErrCodeValidationError, errResp.Error.Code)
}

func TestCreateConversation_ProjectNotFound(t *testing.T) {
	srv, s := testServer(t)
	_, agent, _ := setupConvTestData(t, s)

	body := createConversationRequest{
		DisplayName: "Test Conv",
		ProjectID:   api.NewUUID(), // non-existent project
		Kind:        "group",
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(agent.ID, ""))
	rr := httptest.NewRecorder()
	srv.handleCreateConversation(rr, req)

	require.Equal(t, http.StatusNotFound, rr.Code)
}

// ---- Mux-level integration tests (R-3) ----
// These tests send requests through srv.mux.ServeHTTP to verify the HTTP
// routing layer, not just individual handler functions. The R-1 routing bug
// (POST /api/v1/conversations unreachable) was missed because the original
// tests called handlers directly.

func TestMux_CreateConversation(t *testing.T) {
	srv, s := testServer(t)
	wireSharedWebChatStore(t, srv, s)
	project, agent, _ := setupConvTestData(t, s)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	body := createConversationRequest{
		DisplayName: "Mux Test Conv",
		ProjectID:   project.ID,
		Kind:        "group",
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)

	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())

	var result conversationResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, "Mux Test Conv", result.DisplayName)
	require.Equal(t, "group", result.Kind)
	require.NotEmpty(t, result.ID)
	require.Len(t, result.Participants, 1)
}

func TestMux_ListConversations(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations", nil)
	req = req.WithContext(projectReaderAgentContext(t, s, agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	var result conversationListResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Conversations, 1)
	require.Equal(t, 1, result.Total)
	require.False(t, result.Truncated)
	require.Equal(t, conv.ID, result.Conversations[0].ID)
}

func TestMux_GetConversation(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	var result conversationResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, conv.ID, result.ID)
	require.Equal(t, "Test Conversation", result.DisplayName)
	// GET detail endpoint should include participants.
	require.Len(t, result.Participants, 1)
}

func TestMux_ListMessages(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// Create a test message.
	msg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		AgentID:        agent.ID,
		Sender:         "agent:" + agent.Name,
		SenderID:       agent.ID,
		Recipient:      "user:test@example.com",
		RecipientID:    api.NewUUID(),
		Msg:            "Mux routed message",
		Type:           "instruction",
		ConversationID: conv.ID,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(context.Background(), msg))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages", nil)
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	var result store.ListResult[store.Message]
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Items, 1)
	require.Equal(t, "Mux routed message", result.Items[0].Msg)
}

func TestMux_SetDefaultAgent(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// The agent ID must reference an existing agent (N-1 validation).
	body := setDefaultAgentRequest{AgentID: agent.ID}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	// Verify the default agent was set.
	updated, err := s.GetConversation(context.Background(), conv.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.DefaultAgentID)
	require.Equal(t, agent.ID, *updated.DefaultAgentID)
}

// ---- Participant management tests ----

func TestCreateConversation_DefaultsToAgentProject(t *testing.T) {
	srv, s := testServer(t)
	wireSharedWebChatStore(t, srv, s)
	project, agent, _ := setupConvTestData(t, s)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// Create conversation without specifying projectId.
	body := createConversationRequest{
		DisplayName: "No Project Specified",
		Kind:        "group",
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(agent.ID, project.ID))
	rr := httptest.NewRecorder()
	srv.handleCreateConversation(rr, req)

	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())

	var result conversationResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.NotNil(t, result.ProjectID, "conversation should have project ID set")
	require.Equal(t, project.ID, *result.ProjectID, "project ID should default to agent's project")
}

func TestAddParticipant_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	// Create another agent to add.
	newAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "new-participant",
		Slug:      "new-participant",
		ProjectID: *conv.ProjectID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(context.Background(), newAgent))

	body := addParticipantRequest{
		PrincipalKind: "agent",
		PrincipalID:   newAgent.ID,
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, convProjectID(conv), []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleAddParticipant(rr, req, conv.ID)

	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())

	var result store.ConversationParticipant
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, "agent", result.PrincipalKind)
	require.Equal(t, newAgent.ID, result.PrincipalID)
	require.Equal(t, "member", result.Role)
}

func TestAddParticipant_NotParticipant(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	// Don't add the caller as a participant.

	body := addParticipantRequest{
		PrincipalKind: "agent",
		PrincipalID:   api.NewUUID(),
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleAddParticipant(rr, req, conv.ID)

	// A non-participant gets the same answer as for an unknown conversation.
	require.Equal(t, http.StatusNotFound, rr.Code)
	require.Contains(t, rr.Body.String(), "Conversation not found")
}

func TestAddParticipant_AlreadyExists(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	// Try to add the same agent again.
	body := addParticipantRequest{
		PrincipalKind: "agent",
		PrincipalID:   agent.ID,
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, convProjectID(conv), []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleAddParticipant(rr, req, conv.ID)

	require.Equal(t, http.StatusConflict, rr.Code)
}

func TestAddParticipant_InvalidPrincipalKind(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	body := addParticipantRequest{
		PrincipalKind: "robot",
		PrincipalID:   api.NewUUID(),
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(projectReaderAgentContext(t, s, agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleAddParticipant(rr, req, conv.ID)

	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestAddParticipant_CrossProjectAgent(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	// Create an agent in a DIFFERENT project.
	otherProject := &store.Project{
		ID:   api.NewUUID(),
		Name: "other-project",
		Slug: "other-project",
	}
	require.NoError(t, s.CreateProject(context.Background(), otherProject))

	crossProjectAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "cross-project-agent",
		Slug:      "cross-project-agent",
		ProjectID: otherProject.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(context.Background(), crossProjectAgent))

	body := addParticipantRequest{
		PrincipalKind: "agent",
		PrincipalID:   crossProjectAgent.ID,
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, convProjectID(conv), []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleAddParticipant(rr, req, conv.ID)

	// An agent of another project gets the same answer as an unknown agent.
	require.Equal(t, http.StatusNotFound, rr.Code, "body: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "agent not found")
}

func TestAddParticipant_AgentNotFound(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	body := addParticipantRequest{
		PrincipalKind: "agent",
		PrincipalID:   api.NewUUID(), // non-existent agent
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, convProjectID(conv), []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleAddParticipant(rr, req, conv.ID)

	require.Equal(t, http.StatusNotFound, rr.Code)
}

// TestAddParticipant_SoftDeletedAgentRefused: adding a soft-deleted agent
// of the conversation's own project is refused like an unknown agent, and
// no participant row is written.
func TestAddParticipant_SoftDeletedAgentRefused(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	deletedAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "soft-deleted-participant",
		Slug:      "soft-deleted-participant",
		ProjectID: *conv.ProjectID,
		Phase:     "terminated",
		DeletedAt: time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(context.Background(), deletedAgent))

	body := addParticipantRequest{
		PrincipalKind: "agent",
		PrincipalID:   deletedAgent.ID,
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, convProjectID(conv), []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleAddParticipant(rr, req, conv.ID)

	require.Equal(t, http.StatusNotFound, rr.Code, "body: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "agent not found")

	isParticipant, err := isConversationParticipant(context.Background(), s, conv.ID, "agent", deletedAgent.ID)
	require.NoError(t, err)
	require.False(t, isParticipant, "a soft-deleted agent must not become a participant")
}

func TestAddParticipant_ResolveAgentBySlugAndName(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project, callerAgent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", callerAgent.ID)
	callerCtx := agentContextWithScopes(callerAgent.ID, project.ID, []AgentTokenScope{ScopeProjectRead})

	postJoin := func(principal string) *httptest.ResponseRecorder {
		bodyBytes, _ := json.Marshal(addParticipantRequest{
			PrincipalKind: "agent",
			PrincipalID:   principal,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(callerCtx)
		rr := httptest.NewRecorder()
		srv.handleAddParticipant(rr, req, conv.ID)
		return rr
	}

	// Agent resolved by slug.
	slugAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "Slug Agent",
		Slug:      "slug-agent",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, slugAgent))

	rr := postJoin("slug-agent")
	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())
	var result store.ConversationParticipant
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, slugAgent.ID, result.PrincipalID)

	// Agent resolved by @slug (leading @ stripped).
	atAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "At Agent",
		Slug:      "at-agent",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, atAgent))

	rr = postJoin("@at-agent")
	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, atAgent.ID, result.PrincipalID)

	// Agent resolved by display name (case-insensitive, differs from slug).
	namedAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "Release Coordinator",
		Slug:      "rel-coord",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, namedAgent))

	rr = postJoin("release coordinator")
	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, namedAgent.ID, result.PrincipalID)

	// Ambiguous agent display name (two live agents share Name with different slugs).
	dup1 := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "Shared Worker",
		Slug:      "shared-worker-1",
		ProjectID: project.ID,
		Phase:     "running",
	}
	dup2 := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "Shared Worker",
		Slug:      "shared-worker-2",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, dup1))
	require.NoError(t, s.CreateAgent(ctx, dup2))

	rr = postJoin("Shared Worker")
	require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "ambiguous")

	// Cross-project agent by slug is indistinguishable from an unknown agent.
	otherProject := &store.Project{
		ID:   api.NewUUID(),
		Name: "other-project-resolve",
		Slug: "other-project-resolve",
	}
	require.NoError(t, s.CreateProject(ctx, otherProject))
	otherAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "Secret Agent",
		Slug:      "secret-agent",
		ProjectID: otherProject.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, otherAgent))

	rrOther := postJoin("secret-agent")
	rrUnknown := postJoin("does-not-exist")
	require.Equal(t, http.StatusNotFound, rrOther.Code, "body: %s", rrOther.Body.String())
	require.Equal(t, http.StatusNotFound, rrUnknown.Code, "body: %s", rrUnknown.Body.String())
	require.Equal(t, rrUnknown.Body.String(), rrOther.Body.String(),
		"cross-project agent name must be indistinguishable from unknown agent")

	// Soft-deleted agent by slug is refused as unknown.
	deletedAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "Gone Agent",
		Slug:      "gone-agent",
		ProjectID: project.ID,
		Phase:     "terminated",
		DeletedAt: time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, deletedAgent))

	rrDeleted := postJoin("gone-agent")
	require.Equal(t, http.StatusNotFound, rrDeleted.Code, "body: %s", rrDeleted.Body.String())
	require.Equal(t, rrUnknown.Body.String(), rrDeleted.Body.String())

	// Cross-project agent ID with no local match is indistinguishable from unknown.
	rrOtherID := postJoin(otherAgent.ID)
	require.Equal(t, http.StatusNotFound, rrOtherID.Code, "body: %s", rrOtherID.Body.String())
	require.Equal(t, rrUnknown.Body.String(), rrOtherID.Body.String(),
		"cross-project agent ID must be indistinguishable from unknown agent")

	// Cross-project and soft-deleted agents sharing a Name with a single live
	// local agent must not trigger 409 ambiguous_reference.
	liveShared := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "Secret Agent",
		Slug:      "local-secret-agent",
		ProjectID: project.ID,
		Phase:     "running",
	}
	deletedShared := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "Secret Agent",
		Slug:      "deleted-secret-agent",
		ProjectID: project.ID,
		Phase:     "terminated",
		DeletedAt: time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, liveShared))
	require.NoError(t, s.CreateAgent(ctx, deletedShared))
	rrLiveShared := postJoin("Secret Agent")
	require.Equal(t, http.StatusCreated, rrLiveShared.Code, "body: %s", rrLiveShared.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrLiveShared.Body.Bytes(), &result))
	require.Equal(t, liveShared.ID, result.PrincipalID)

	// Existence-oracle regression: a local agent whose Name matches another
	// project's agent ID (with a different slug) must resolve identically to a
	// local agent whose Name is an unknown UUID.
	decoyOther := &store.Agent{
		ID:        api.NewUUID(),
		Name:      otherAgent.ID,
		Slug:      "decoy-other-agent-id",
		ProjectID: project.ID,
		Phase:     "running",
	}
	unknownAgentID := api.NewUUID()
	decoyUnknown := &store.Agent{
		ID:        api.NewUUID(),
		Name:      unknownAgentID,
		Slug:      "decoy-unknown-agent-id",
		ProjectID: project.ID,
		Phase:     "running",
	}
	decoyDeleted := &store.Agent{
		ID:        api.NewUUID(),
		Name:      deletedAgent.ID,
		Slug:      "decoy-deleted-agent-id",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, decoyOther))
	require.NoError(t, s.CreateAgent(ctx, decoyUnknown))
	require.NoError(t, s.CreateAgent(ctx, decoyDeleted))

	rrDecoyOther := postJoin(otherAgent.ID)
	rrDecoyUnknown := postJoin(unknownAgentID)
	rrDecoyDeleted := postJoin(deletedAgent.ID)
	require.Equal(t, http.StatusCreated, rrDecoyOther.Code,
		"local agent named after cross-project agent ID must resolve (no oracle); body: %s", rrDecoyOther.Body.String())
	require.Equal(t, http.StatusCreated, rrDecoyUnknown.Code, "body: %s", rrDecoyUnknown.Body.String())
	require.Equal(t, http.StatusCreated, rrDecoyDeleted.Code,
		"local agent named after soft-deleted agent ID must resolve (no oracle); body: %s", rrDecoyDeleted.Body.String())

	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrDecoyOther.Body.Bytes(), &result))
	require.Equal(t, decoyOther.ID, result.PrincipalID)
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrDecoyUnknown.Body.Bytes(), &result))
	require.Equal(t, decoyUnknown.ID, result.PrincipalID)
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrDecoyDeleted.Body.Bytes(), &result))
	require.Equal(t, decoyDeleted.ID, result.PrincipalID)
}

type nilAgentListFaultStore struct {
	store.Store
	fault *storeFaultSwitch
}

func (n *nilAgentListFaultStore) ListAgents(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
	if !n.fault.Active() {
		return n.Store.ListAgents(ctx, filter, opts)
	}
	return nil, nil
}

// TestAddParticipant_ResolveAgentNilListResult verifies that a nil page from
// ListAgents (with nil error) does not panic in resolveAddParticipantAgent and
// returns the standard 404 agent-not-found response.
func TestAddParticipant_ResolveAgentNilListResult(t *testing.T) {
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *nilAgentListFaultStore {
		return &nilAgentListFaultStore{Store: inner, fault: f}
	})
	project, callerAgent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", callerAgent.ID)
	callerCtx := agentContextWithScopes(callerAgent.ID, project.ID, []AgentTokenScope{ScopeProjectRead})

	fault.Arm()

	bodyBytes, _ := json.Marshal(addParticipantRequest{
		PrincipalKind: "agent",
		PrincipalID:   "no-such-agent-name",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(callerCtx)
	rr := httptest.NewRecorder()
	srv.handleAddParticipant(rr, req, conv.ID)

	require.Equal(t, http.StatusNotFound, rr.Code, "body: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "agent not found")
}

func TestAddParticipant_ResolveUserByEmailAndHandle(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project, callerAgent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", callerAgent.ID)
	callerCtx := agentContextWithScopes(callerAgent.ID, project.ID, []AgentTokenScope{ScopeProjectRead})

	addProjectMember := func(email, displayName string) *store.User {
		u := &store.User{
			ID:          api.NewUUID(),
			Email:       email,
			DisplayName: displayName,
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     time.Now().UTC(),
		}
		createTestUserWithProjectRole(t, s, u.ID, u.Email, project.ID, store.ProjectRoleMember)
		// Update display name so handle resolution can match it.
		stored, err := s.GetUser(ctx, u.ID)
		require.NoError(t, err)
		stored.DisplayName = displayName
		require.NoError(t, s.UpdateUser(ctx, stored))
		return stored
	}

	postJoin := func(principal string) *httptest.ResponseRecorder {
		bodyBytes, _ := json.Marshal(addParticipantRequest{
			PrincipalKind: "user",
			PrincipalID:   principal,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", bytes.NewReader(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(callerCtx)
		rr := httptest.NewRecorder()
		srv.handleAddParticipant(rr, req, conv.ID)
		return rr
	}

	// 1. User by email (case-insensitive).
	uEmail := addProjectMember("alice@example.com", "Alice Example")
	rr := postJoin("ALICE@EXAMPLE.COM")
	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())
	var result store.ConversationParticipant
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, "user", result.PrincipalKind)
	require.Equal(t, uEmail.ID, result.PrincipalID)

	// 2. User by @email (leading @ stripped).
	uAtEmail := addProjectMember("carol@example.com", "Carol Example")
	rr = postJoin("@carol@example.com")
	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, uAtEmail.ID, result.PrincipalID)

	// 3. User by hyphenated display-name slug.
	uSlug := addProjectMember("bob.jones@example.com", "Bob Jones")
	rr = postJoin("bob-jones")
	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, uSlug.ID, result.PrincipalID)

	// 4. User by email local part.
	uLocal := addProjectMember("diana@example.com", "Different Name")
	rr = postJoin("diana")
	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, uLocal.ID, result.PrincipalID)

	// 5. User by raw ID.
	uID := addProjectMember("erin@example.com", "Erin Raw")
	rr = postJoin(uID.ID)
	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Equal(t, uID.ID, result.PrincipalID)

	// 6. Ambiguous handle (two project members with same email local part).
	_ = addProjectMember("alex@corp.example", "Alex Corp")
	_ = addProjectMember("alex@partner.example", "Alex Partner")
	rr = postJoin("alex")
	require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "ambiguous")

	// 7. Unknown user vs outsider (exists in hub, not in project):
	// both must produce the exact same error so existence is not leaked.
	outsider := &store.User{
		ID:          api.NewUUID(),
		Email:       "outsider@example.com",
		DisplayName: "Outsider Person",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, outsider))

	rrUnknownEmail := postJoin("nobody@example.com")
	rrOutsiderEmail := postJoin(outsider.Email)
	rrOutsiderHandle := postJoin("outsider-person")
	rrOutsiderID := postJoin(outsider.ID)

	require.Equal(t, http.StatusBadRequest, rrUnknownEmail.Code, "body: %s", rrUnknownEmail.Body.String())
	require.Equal(t, rrUnknownEmail.Code, rrOutsiderEmail.Code)
	require.Equal(t, rrUnknownEmail.Body.String(), rrOutsiderEmail.Body.String(),
		"outsider email must be indistinguishable from unknown email")
	require.Equal(t, rrUnknownEmail.Code, rrOutsiderHandle.Code)
	require.Equal(t, rrUnknownEmail.Body.String(), rrOutsiderHandle.Body.String(),
		"outsider handle must be indistinguishable from unknown user")
	require.Equal(t, rrUnknownEmail.Code, rrOutsiderID.Code)
	require.Equal(t, rrUnknownEmail.Body.String(), rrOutsiderID.Body.String(),
		"outsider ID must be indistinguishable from unknown user")

	// 8. Existence-oracle regression: a project member setting DisplayName to
	// an outsider's email or UUID must behave identically to setting it to an
	// unregistered email or unknown UUID (no short-circuit before handle fallback).
	decoyVictimEmail := addProjectMember("decoy-email-1@example.com", outsider.Email)
	decoyUnknownEmail := addProjectMember("decoy-email-2@example.com", "never-registered@example.com")

	rrProbeVictimEmail := postJoin(outsider.Email)
	rrProbeUnknownEmail := postJoin("never-registered@example.com")
	require.Equal(t, http.StatusCreated, rrProbeVictimEmail.Code,
		"displayName matching outsider email must resolve project member (no oracle); body: %s", rrProbeVictimEmail.Body.String())
	require.Equal(t, http.StatusCreated, rrProbeUnknownEmail.Code, "body: %s", rrProbeUnknownEmail.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrProbeVictimEmail.Body.Bytes(), &result))
	require.Equal(t, decoyVictimEmail.ID, result.PrincipalID)
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrProbeUnknownEmail.Body.Bytes(), &result))
	require.Equal(t, decoyUnknownEmail.ID, result.PrincipalID)

	// Re-probing when already a participant must also match (409 already_exists).
	rrProbeVictimEmailDup := postJoin(outsider.Email)
	rrProbeUnknownEmailDup := postJoin("never-registered@example.com")
	require.Equal(t, http.StatusConflict, rrProbeVictimEmailDup.Code, "body: %s", rrProbeVictimEmailDup.Body.String())
	require.Equal(t, rrProbeUnknownEmailDup.Code, rrProbeVictimEmailDup.Code)
	require.Equal(t, rrProbeUnknownEmailDup.Body.String(), rrProbeVictimEmailDup.Body.String())

	unknownUserID := api.NewUUID()
	decoyVictimUUID := addProjectMember("decoy-uuid-1@example.com", outsider.ID)
	decoyUnknownUUID := addProjectMember("decoy-uuid-2@example.com", unknownUserID)

	rrProbeVictimUUID := postJoin(outsider.ID)
	rrProbeUnknownUUID := postJoin(unknownUserID)
	require.Equal(t, http.StatusCreated, rrProbeVictimUUID.Code,
		"displayName matching outsider UUID must resolve project member (no oracle); body: %s", rrProbeVictimUUID.Body.String())
	require.Equal(t, http.StatusCreated, rrProbeUnknownUUID.Code, "body: %s", rrProbeUnknownUUID.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrProbeVictimUUID.Body.Bytes(), &result))
	require.Equal(t, decoyVictimUUID.ID, result.PrincipalID)
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrProbeUnknownUUID.Body.Bytes(), &result))
	require.Equal(t, decoyUnknownUUID.ID, result.PrincipalID)

	// 9. Suspended project member: refused identically to an unknown user by
	// ID, email, display-name slug, and email local part, and does not cause
	// ambiguity with an active project member sharing a handle.
	suspendedUser := addProjectMember("suspended@example.com", "Suspended Member")
	suspendedUser.Status = store.UserStatusSuspended
	require.NoError(t, s.UpdateUser(ctx, suspendedUser))

	for _, ref := range []string{suspendedUser.ID, suspendedUser.Email, "suspended-member", "suspended"} {
		rrSusp := postJoin(ref)
		require.Equal(t, rrUnknownEmail.Code, rrSusp.Code, "suspended ref %q body: %s", ref, rrSusp.Body.String())
		require.Equal(t, rrUnknownEmail.Body.String(), rrSusp.Body.String(),
			"suspended project member ref %q must be indistinguishable from unknown user", ref)
	}

	activeShared := addProjectMember("sharedlocal@active.example", "Active Shared")
	suspendedShared := addProjectMember("sharedlocal@suspended.example", "Suspended Shared")
	suspendedShared.Status = store.UserStatusSuspended
	require.NoError(t, s.UpdateUser(ctx, suspendedShared))

	rrShared := postJoin("sharedlocal")
	require.Equal(t, http.StatusCreated, rrShared.Code,
		"suspended member must not cause 409 ambiguity with active member; body: %s", rrShared.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrShared.Body.Bytes(), &result))
	require.Equal(t, activeShared.ID, result.PrincipalID)

	// 10. Group-derived project member resolves by handle (display-name slug).
	groupUser := &store.User{
		ID:          api.NewUUID(),
		Email:       "grace@example.com",
		DisplayName: "Grace Hopper",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, groupUser))
	memberGroup := &store.Group{
		ID:        api.NewUUID(),
		Name:      "Join Resolve Group",
		Slug:      "join-resolve-group",
		GroupType: store.GroupTypeExplicit,
		OwnerID:   uEmail.ID,
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}
	require.NoError(t, s.CreateGroup(ctx, memberGroup))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    memberGroup.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   groupUser.ID,
		Role:       store.GroupMemberRoleMember,
		AddedAt:    time.Now().UTC(),
	}))
	memberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		PrincipalType:    store.RoleBindingPrincipalGroup,
		PrincipalID:      memberGroup.ID,
		RoleDefinitionID: memberRD.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
		CreatedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	rrGroupHandle := postJoin("grace-hopper")
	require.Equal(t, http.StatusCreated, rrGroupHandle.Code,
		"group-derived project member should resolve by handle; body: %s", rrGroupHandle.Body.String())
	result = store.ConversationParticipant{}
	require.NoError(t, json.Unmarshal(rrGroupHandle.Body.Bytes(), &result))
	require.Equal(t, groupUser.ID, result.PrincipalID)
}

func TestLeaveConversation_HappyPath(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/leave", nil)
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleLeaveConversation(rr, req, conv.ID)

	require.Equal(t, http.StatusNoContent, rr.Code)

	// Verify the agent is no longer a participant.
	isParticipant, err := isConversationParticipant(context.Background(), s, conv.ID, "agent", agent.ID)
	require.NoError(t, err)
	require.False(t, isParticipant, "agent should no longer be a participant")
}

func TestLeaveConversation_NotParticipant(t *testing.T) {
	srv, s := testServer(t)
	_, agent, conv := setupConvTestData(t, s)
	// Don't add the agent as a participant.

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/leave", nil)
	req = req.WithContext(agentContext(agent.ID, convProjectID(conv)))
	rr := httptest.NewRecorder()
	srv.handleLeaveConversation(rr, req, conv.ID)

	require.Equal(t, http.StatusForbidden, rr.Code)
}

// ---- Security fix tests ----

func TestHandleCreateConversation_ProjectAuthorizationDenied(t *testing.T) {
	srv, s := testServer(t)
	project, _, _ := setupConvTestData(t, s)

	// Create a separate agent in a different project — it has NO access to `project`.
	otherProject := &store.Project{
		ID:   api.NewUUID(),
		Name: "other-project",
		Slug: "other-project",
	}
	require.NoError(t, s.CreateProject(context.Background(), otherProject))

	otherAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "other-agent",
		Slug:      "other-agent",
		ProjectID: otherProject.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(context.Background(), otherAgent))

	body := createConversationRequest{
		DisplayName: "Unauthorized Conv",
		ProjectID:   project.ID, // target project the agent has no access to
		Kind:        "group",
	}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(otherAgent.ID, otherProject.ID))
	rr := httptest.NewRecorder()
	srv.handleCreateConversation(rr, req)

	require.Equal(t, http.StatusForbidden, rr.Code,
		"agent without project access should be denied; body: %s", rr.Body.String())
}

func TestHandleSetDefaultAgent_AgentProjectUnauthorized(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a global conversation (no project).
	now := time.Now().UTC()
	globalConv := &store.Conversation{
		ID:             api.NewUUID(),
		Kind:           "group",
		Surface:        "native",
		DisplayName:    "Global Conversation",
		DriftState:     "active",
		LastActivityAt: now,
		CreatedAt:      now,
	}
	require.NoError(t, s.CreateConversation(ctx, globalConv))

	// Create a participant agent in its own project.
	participantProject := &store.Project{
		ID:   api.NewUUID(),
		Name: "participant-project",
		Slug: "participant-project",
	}
	require.NoError(t, s.CreateProject(ctx, participantProject))

	participantAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "participant-agent",
		Slug:      "participant-agent",
		ProjectID: participantProject.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, participantAgent))
	addConvParticipant(t, s, globalConv.ID, "agent", participantAgent.ID)

	// Create an agent in a project the participant has NO access to.
	restrictedProject := &store.Project{
		ID:   api.NewUUID(),
		Name: "restricted-project",
		Slug: "restricted-project",
	}
	require.NoError(t, s.CreateProject(ctx, restrictedProject))

	restrictedAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "restricted-agent",
		Slug:      "restricted-agent",
		ProjectID: restrictedProject.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, restrictedAgent))

	// Try to set the restricted agent as default — should be denied (403).
	body := setDefaultAgentRequest{AgentID: restrictedAgent.ID}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+globalConv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContext(participantAgent.ID, participantProject.ID))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, globalConv.ID)

	require.Equal(t, http.StatusForbidden, rr.Code,
		"participant without access to the agent's project should be denied; body: %s", rr.Body.String())
}

func TestHandleSetDefaultAgent_CrossProjectDenied(t *testing.T) {
	srv, s := testServer(t)
	project, agent, conv := setupConvTestData(t, s)
	addConvParticipant(t, s, conv.ID, "agent", agent.ID)
	grantAgentProjectAccess(t, s, agent.ID, project.ID)

	// Create an agent in a DIFFERENT project.
	otherProject := &store.Project{
		ID:   api.NewUUID(),
		Name: "other-project",
		Slug: "other-project",
	}
	require.NoError(t, s.CreateProject(context.Background(), otherProject))

	crossAgent := &store.Agent{
		ID:        api.NewUUID(),
		Name:      "cross-project-agent",
		Slug:      "cross-project-agent",
		ProjectID: otherProject.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(context.Background(), crossAgent))

	body := setDefaultAgentRequest{AgentID: crossAgent.ID}
	bodyBytes, _ := json.Marshal(body)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+conv.ID+"/default-agent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(agent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleSetDefaultAgent(rr, req, conv.ID)

	require.Equal(t, http.StatusBadRequest, rr.Code,
		"setting a cross-project agent should be rejected; body: %s", rr.Body.String())
}

// TestConversationHandlers_StoreErrorShape verifies that conversation handlers
// map store errors via writeStoreErr rather than passing resource names as the
// requestID argument to writeErrorFromErr (ptone/scion#11249).
func TestConversationHandlers_StoreErrorShape(t *testing.T) {
	t.Run("handleGetConversation_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		project, agent, _ := setupConvTestData(t, s)
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+missingID, nil)
		req = req.WithContext(agentContext(agent.ID, project.ID))
		rr := httptest.NewRecorder()
		srv.handleGetConversation(rr, req, missingID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Conversation not found")
	})

	t.Run("handleGetConversationMessage_conversation_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		project, agent, _ := setupConvTestData(t, s)
		missingConvID := api.NewUUID()
		missingMsgID := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+missingConvID+"/messages/"+missingMsgID, nil)
		req = req.WithContext(agentContext(agent.ID, project.ID))
		rr := httptest.NewRecorder()
		srv.handleGetConversationMessage(rr, req, missingConvID, missingMsgID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Conversation not found")
	})

	t.Run("handleGetConversationMessage_message_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		project, agent, conv := setupConvTestData(t, s)
		addConvParticipant(t, s, conv.ID, "agent", agent.ID)
		missingMsgID := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages/"+missingMsgID, nil)
		req = req.WithContext(projectReaderAgentContext(t, s, agent.ID, project.ID))
		rr := httptest.NewRecorder()
		srv.handleGetConversationMessage(rr, req, conv.ID, missingMsgID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message not found")
	})

	t.Run("handleSetDefaultAgent_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		project, agent, _ := setupConvTestData(t, s)
		missingID := api.NewUUID()

		body, err := json.Marshal(setDefaultAgentRequest{AgentID: agent.ID})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+missingID+"/default-agent", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(agentContext(agent.ID, project.ID))
		rr := httptest.NewRecorder()
		srv.handleSetDefaultAgent(rr, req, missingID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Conversation not found")
	})

	t.Run("handleLeaveConversation_token_conversation_not_found", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetConversation: func(_ context.Context, _ string) (*store.Conversation, error) {
					return nil, store.ErrNotFound
				},
			}
		})
		project, _, conv := setupConvTestData(t, s)
		baseUser := NewAuthenticatedUser(api.NewUUID(), "leave-token@example.com", "Leave Token User", "member", "api")
		addConvParticipant(t, s, conv.ID, "user", baseUser.ID())
		scoped := NewScopedUserIdentity(baseUser, project.ID, []string{"inbox:write"})

		fault.Arm()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations/"+conv.ID+"/leave", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), scoped))
		rr := httptest.NewRecorder()
		srv.handleLeaveConversation(rr, req, conv.ID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Conversation not found")
	})

	t.Run("writeConvReadError_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		project, agent, _ := setupConvTestData(t, s)
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+missingID+"/messages", nil)
		req = req.WithContext(agentContext(agent.ID, project.ID))
		rr := httptest.NewRecorder()
		srv.handleConvListMessages(rr, req, missingID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Conversation not found")
	})

	t.Run("resolveVisibleConversation_not_found", func(t *testing.T) {
		srv, _ := testServer(t)
		missingID := api.NewUUID()
		user := NewAuthenticatedUser(api.NewUUID(), "lifecycle-user@example.com", "Lifecycle User", "member", "web")

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/conversations/"+missingID, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), user))
		rr := httptest.NewRecorder()
		conv, ok := (&conversationLifecycle{s: srv}).resolveVisibleConversation(rr, req, user, missingID)
		require.False(t, ok)
		require.Nil(t, conv)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Conversation not found")
	})

	t.Run("handleGetConversation_internal_error", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetConversation: func(_ context.Context, _ string) (*store.Conversation, error) {
					return nil, errors.New("injected store failure")
				},
			}
		})
		project, agent, conv := setupConvTestData(t, s)

		fault.Arm()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
		req = req.WithContext(agentContext(agent.ID, project.ID))
		rr := httptest.NewRecorder()
		srv.handleGetConversation(rr, req, conv.ID)

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})
}

func TestCreateConversation_WithInitialParticipants(t *testing.T) {
	srv, s := testServer(t)
	wireSharedWebChatStore(t, srv, s)
	ctx := context.Background()
	project, callerAgent, _ := setupConvTestData(t, s)
	grantAgentProjectAccess(t, s, callerAgent.ID, project.ID)

	peerAgent := &store.Agent{
		ID:          api.NewUUID(),
		Name:        "Peer Worker",
		Slug:        "peer-worker",
		ProjectID:   project.ID,
		Phase:       "running",
		MessageMode: "project",
	}
	require.NoError(t, s.CreateAgent(ctx, peerAgent))

	memberUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, memberUserID, "alice@example.com", project.ID, store.ProjectRoleMember)
	storedUser, err := s.GetUser(ctx, memberUserID)
	require.NoError(t, err)
	storedUser.DisplayName = "Alice Example"
	require.NoError(t, s.UpdateUser(ctx, storedUser))

	handleUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, handleUserID, "bob.jones@example.com", project.ID, store.ProjectRoleMember)
	storedBob, err := s.GetUser(ctx, handleUserID)
	require.NoError(t, err)
	storedBob.DisplayName = "Bob Jones"
	require.NoError(t, s.UpdateUser(ctx, storedBob))

	body := createConversationRequest{
		DisplayName: "Team Sync",
		ProjectID:   project.ID,
		Kind:        "group",
		Participants: []addParticipantRequest{
			{PrincipalKind: "agent", PrincipalID: "peer-worker"},
			{PrincipalKind: "agent", PrincipalID: callerAgent.Slug}, // self-creator: deduplicated
			{PrincipalKind: "user", PrincipalID: "alice@example.com"},
			{PrincipalKind: "user", PrincipalID: "alice-example"}, // duplicate of alice: deduplicated
			{PrincipalKind: "user", PrincipalID: "bob-jones"},
		},
	}
	bodyBytes, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentContextWithScopes(callerAgent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	rr := httptest.NewRecorder()
	srv.handleCreateConversation(rr, req)

	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())

	var result conversationGetResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Participants, 4)

	gotKeys := make([]string, 0, len(result.Participants))
	modesByKey := make(map[string]string, len(result.Participants))
	for _, p := range result.Participants {
		key := p.PrincipalKind + ":" + p.PrincipalID
		gotKeys = append(gotKeys, key)
		modesByKey[key] = p.MessageMode
	}
	require.ElementsMatch(t, []string{
		"agent:" + callerAgent.ID,
		"agent:" + peerAgent.ID,
		"user:" + memberUserID,
		"user:" + handleUserID,
	}, gotKeys)
	require.Equal(t, "project", modesByKey["agent:"+peerAgent.ID])
	require.Empty(t, modesByKey["user:"+memberUserID])
	require.Empty(t, modesByKey["user:"+handleUserID])

	storedParticipants, err := s.ListParticipants(ctx, result.ID)
	require.NoError(t, err)
	require.Len(t, storedParticipants, 4)
}

func TestCreateConversation_WithInitialParticipants_UserCaller(t *testing.T) {
	srv, s := testServer(t)
	wireSharedWebChatStore(t, srv, s)
	ctx := context.Background()
	project, _, _ := setupConvTestData(t, s)

	callerUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, callerUserID, "owner@example.com", project.ID, store.ProjectRoleMember)

	peerUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, peerUserID, "teammate@example.com", project.ID, store.ProjectRoleMember)

	ownedAgent := &store.Agent{
		ID:          api.NewUUID(),
		Name:        "Owned Worker",
		Slug:        "owned-worker",
		ProjectID:   project.ID,
		OwnerID:     callerUserID,
		Ancestry:    []string{callerUserID},
		Phase:       "running",
		MessageMode: store.MessageModeOwner,
	}
	require.NoError(t, s.CreateAgent(ctx, ownedAgent))

	body := createConversationRequest{
		DisplayName: "Owner Sync",
		ProjectID:   project.ID,
		Kind:        "group",
		Participants: []addParticipantRequest{
			{PrincipalKind: "agent", PrincipalID: ownedAgent.Slug},
			{PrincipalKind: "user", PrincipalID: "owner@example.com"}, // self-creator: deduplicated
			{PrincipalKind: "user", PrincipalID: "teammate@example.com"},
		},
	}
	bodyBytes, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(ctx, NewAuthenticatedUser(callerUserID, "owner@example.com", "Owner", "member", "cli")))
	rr := httptest.NewRecorder()
	srv.handleCreateConversation(rr, req)

	require.Equal(t, http.StatusCreated, rr.Code, "body: %s", rr.Body.String())

	var result conversationGetResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	require.Len(t, result.Participants, 3)

	gotKeys := make([]string, 0, len(result.Participants))
	modesByKey := make(map[string]string, len(result.Participants))
	for _, p := range result.Participants {
		key := p.PrincipalKind + ":" + p.PrincipalID
		gotKeys = append(gotKeys, key)
		modesByKey[key] = p.MessageMode
	}
	require.ElementsMatch(t, []string{
		"user:" + callerUserID,
		"user:" + peerUserID,
		"agent:" + ownedAgent.ID,
	}, gotKeys)
	require.Equal(t, store.MessageModeOwner, modesByKey["agent:"+ownedAgent.ID])
	require.Empty(t, modesByKey["user:"+callerUserID])
	require.Empty(t, modesByKey["user:"+peerUserID])

	storedParticipants, err := s.ListParticipants(ctx, result.ID)
	require.NoError(t, err)
	require.Len(t, storedParticipants, 3)
}

func TestCreateConversation_InvalidInitialParticipantLeavesNothingBehind(t *testing.T) {
	srv, s := testServer(t)
	wireSharedWebChatStore(t, srv, s)
	ctx := context.Background()
	project, callerAgent, _ := setupConvTestData(t, s)
	grantAgentProjectAccess(t, s, callerAgent.ID, project.ID)

	otherProject := &store.Project{
		ID:   api.NewUUID(),
		Name: "other-project",
		Slug: "other-project",
	}
	require.NoError(t, s.CreateProject(ctx, otherProject))

	crossAgent := &store.Agent{
		ID:          api.NewUUID(),
		Name:        "cross-agent",
		Slug:        "cross-agent",
		ProjectID:   otherProject.ID,
		Phase:       "running",
		MessageMode: "project",
	}
	require.NoError(t, s.CreateAgent(ctx, crossAgent))

	restrictedAgent := &store.Agent{
		ID:          api.NewUUID(),
		Name:        "restricted-agent",
		Slug:        "restricted-agent",
		ProjectID:   project.ID,
		Phase:       "running",
		MessageMode: "none",
	}
	require.NoError(t, s.CreateAgent(ctx, restrictedAgent))

	validAgent := &store.Agent{
		ID:          api.NewUUID(),
		Name:        "valid-agent",
		Slug:        "valid-agent",
		ProjectID:   project.ID,
		Phase:       "running",
		MessageMode: "project",
	}
	require.NoError(t, s.CreateAgent(ctx, validAgent))

	outsiderUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, outsiderUserID, "outsider@example.com", otherProject.ID, store.ProjectRoleMember)

	tooManyValid := make([]addParticipantRequest, maxCreateConversationParticipants+1)
	tooManyUnknown := make([]addParticipantRequest, maxCreateConversationParticipants+1)
	for i := range tooManyValid {
		tooManyValid[i] = addParticipantRequest{PrincipalKind: "agent", PrincipalID: validAgent.Slug}
		tooManyUnknown[i] = addParticipantRequest{PrincipalKind: "agent", PrincipalID: "no-such-agent"}
	}

	beforeConvs, err := s.ListConversations(ctx, store.ConversationFilter{ProjectID: project.ID}, store.ListOptions{})
	require.NoError(t, err)
	baselineCount := len(beforeConvs.Items)

	tests := []struct {
		name         string
		participants []addParticipantRequest
		wantStatus   int
	}{
		{
			name:         "unknown agent",
			participants: []addParticipantRequest{{PrincipalKind: "agent", PrincipalID: "no-such-agent"}},
			wantStatus:   http.StatusNotFound,
		},
		{
			name: "mixed valid and unknown agent",
			participants: []addParticipantRequest{
				{PrincipalKind: "agent", PrincipalID: validAgent.Slug},
				{PrincipalKind: "agent", PrincipalID: "no-such-agent"},
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name:         "cross-project agent",
			participants: []addParticipantRequest{{PrincipalKind: "agent", PrincipalID: crossAgent.ID}},
			wantStatus:   http.StatusNotFound,
		},
		{
			name:         "agent disallowed by message mode",
			participants: []addParticipantRequest{{PrincipalKind: "agent", PrincipalID: restrictedAgent.Slug}},
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "unknown user",
			participants: []addParticipantRequest{{PrincipalKind: "user", PrincipalID: "nobody@example.com"}},
			wantStatus:   http.StatusBadRequest,
		},
		{
			name:         "non-member user",
			participants: []addParticipantRequest{{PrincipalKind: "user", PrincipalID: "outsider@example.com"}},
			wantStatus:   http.StatusBadRequest,
		},
		{
			name:         "invalid principal kind",
			participants: []addParticipantRequest{{PrincipalKind: "bot", PrincipalID: "helper"}},
			wantStatus:   http.StatusBadRequest,
		},
		{
			name:         "too many initial participants (repeated valid agent)",
			participants: tooManyValid,
			wantStatus:   http.StatusBadRequest,
		},
		{
			name:         "too many initial participants (rejected before resolution)",
			participants: tooManyUnknown,
			wantStatus:   http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := createConversationRequest{
				DisplayName:  "Should Not Exist " + tc.name,
				ProjectID:    project.ID,
				Kind:         "group",
				Participants: tc.participants,
			}
			bodyBytes, err := json.Marshal(body)
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(agentContextWithScopes(callerAgent.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
			rr := httptest.NewRecorder()
			srv.handleCreateConversation(rr, req)

			require.Equal(t, tc.wantStatus, rr.Code, "body: %s", rr.Body.String())

			afterConvs, err := s.ListConversations(ctx, store.ConversationFilter{ProjectID: project.ID}, store.ListOptions{})
			require.NoError(t, err)
			require.Len(t, afterConvs.Items, baselineCount, "failed create must not leave a conversation behind")
		})
	}
}
