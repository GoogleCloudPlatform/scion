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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// postOutboundWithRefAndConv sends a request with BOTH conversation_ref and
// conversation_id, which must be rejected.
func postOutboundWithRefAndConv(t *testing.T, srv *Server, projectID, agentID, recipientEmail, msg, convRef, convID string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(OutboundMessageRequest{
		Recipient:       "user:" + recipientEmail,
		Msg:             msg,
		ConversationRef: convRef,
		ConversationID:  convID,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/outbound-message", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: agentID},
		ProjectID: projectID,
	}}))

	rr := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(rr, req, agentID)
	return rr
}

// ---------------------------------------------------------------------------
// DEF-142 P3 step 1: mutual exclusion — both ref and id is a 400.
// ---------------------------------------------------------------------------

func TestDEF142_P3_MutualExclusion_BothRefAndID(t *testing.T) {
	srv, _, project, agent, user := def138Setup(t)

	rr := postOutboundWithRefAndConv(t, srv, project.ID, agent.ID, user.Email,
		"should-be-rejected", "#some-thread", "00000000-0000-0000-0000-000000000001")
	require.Equal(t, http.StatusBadRequest, rr.Code,
		"setting both conversation_ref and conversation_id must be rejected")
	assert.Contains(t, rr.Body.String(), "mutually exclusive")
}

// ---------------------------------------------------------------------------
// DEF-142 P3 step 3: ConversationRef resolves a conv:<uuid> reference
// through the handler. The resolved ID flows through the DEF-138 auth
// block (step 4), and asserted=true (step 5).
// ---------------------------------------------------------------------------

func TestDEF142_P3_ConversationRef_ConvUUID(t *testing.T) {
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()

	// Create a group conversation the agent's project owns.
	conv := &store.Conversation{
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + project.ID + ":d142-conv-uuid",
		ProjectID:   &project.ID,
		DriftState:  "active",
		DisplayName: "d142-conv-uuid",
	}
	created, err := s.UpsertConversationByExternalRef(ctx, conv)
	require.NoError(t, err)

	// Agent must be a participant for Resolve's post-resolution auth check
	// on the conv:<uuid> path (which checks participant membership for
	// group conversations via project containment — actually group is exempt
	// from participant check, but conv:<uuid> still requires project match).

	// Send with conversation_ref = conv:<uuid>
	rr := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"hello via conv ref", "conv:"+created.ID)
	require.Equal(t, http.StatusOK, rr.Code,
		"conv:<uuid> reference should resolve and authorize successfully")
}

// ---------------------------------------------------------------------------
// DEF-142 P3: ConversationRef with a #thread reference resolves and
// authorizes through the existing DEF-138 block.
// ---------------------------------------------------------------------------

func TestDEF142_P3_ConversationRef_ThreadRef(t *testing.T) {
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()

	// Create a group conversation with a display name.
	conv := &store.Conversation{
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + project.ID + ":d142-thread-ref",
		ProjectID:   &project.ID,
		DriftState:  "active",
		DisplayName: "d142-thread-ref",
	}
	_, err := s.UpsertConversationByExternalRef(ctx, conv)
	require.NoError(t, err)

	// Send with conversation_ref = #d142-thread-ref
	rr := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"hello via thread ref", "#d142-thread-ref")
	require.Equal(t, http.StatusOK, rr.Code,
		"#thread reference should resolve and authorize successfully")
}

// ---------------------------------------------------------------------------
// DEF-142 P3: ConversationRef with a not-found reference → 400.
// ---------------------------------------------------------------------------

func TestDEF142_P3_ConversationRef_NotFound(t *testing.T) {
	srv, _, project, agent, user := def138Setup(t)

	rr := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"hello nowhere", "#nonexistent-thread-xyz")
	require.Equal(t, http.StatusBadRequest, rr.Code,
		"#nonexistent reference should return 400")
	// AC-3: collapsed response — no reason-specific text.
	assert.Contains(t, rr.Body.String(), "could not be resolved")
}

// ---------------------------------------------------------------------------
// DEF-142 P3: ConversationRef with an ambiguous thread → 400 with
// candidates listed.
// ---------------------------------------------------------------------------

func TestDEF142_P3_ConversationRef_Ambiguous(t *testing.T) {
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()

	// DEF-140 fork path: two group conversations, same display name,
	// different surfaces.
	for _, surface := range []string{"native", "discord"} {
		conv := &store.Conversation{
			Kind:        "group",
			Surface:     surface,
			ExternalRef: "thread:" + project.ID + ":d142-ambig-" + surface,
			ProjectID:   &project.ID,
			DriftState:  "active",
			DisplayName: "d142-ambig-thread",
		}
		_, err := s.UpsertConversationByExternalRef(ctx, conv)
		require.NoError(t, err)
	}

	rr := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"hello ambig", "#d142-ambig-thread")
	require.Equal(t, http.StatusBadRequest, rr.Code,
		"ambiguous #thread must be rejected")
	assert.Contains(t, rr.Body.String(), "ambiguous")
}

// ---------------------------------------------------------------------------
// DEF-142 P3: ConversationRef with invalid format → 400.
// ---------------------------------------------------------------------------

func TestDEF142_P3_ConversationRef_InvalidFormat(t *testing.T) {
	srv, _, project, agent, user := def138Setup(t)

	rr := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"hello bad ref", "not-a-valid-ref")
	require.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "resolution failed")
}

// ---------------------------------------------------------------------------
// DEF-142 P3 step 5 + DEF-141 integration: ConversationRef sets
// asserted=true → explicit_routes increments, not derived_routes.
// Uses broker setup for counter observation.
// ---------------------------------------------------------------------------

func TestDEF142_P3_ConversationRef_SetsAsserted(t *testing.T) {
	srv, s, project, agent, user := def141BrokerSetup(t)
	ctx := context.Background()

	// Create a group conversation the agent's project owns.
	conv := &store.Conversation{
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + project.ID + ":d142-asserted-test",
		ProjectID:   &project.ID,
		DriftState:  "active",
		DisplayName: "d142-asserted-test",
	}
	_, err := s.UpsertConversationByExternalRef(ctx, conv)
	require.NoError(t, err)

	// Snapshot counters before.
	explicitBefore := messaging.DivergenceMetrics.ExplicitRoutes()
	derivedBefore := messaging.DivergenceMetrics.DerivedRoutes()

	rr := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"hello asserted via ref", "#d142-asserted-test")
	require.Equal(t, http.StatusOK, rr.Code)

	// Give async broker delivery time to complete.
	time.Sleep(200 * time.Millisecond)

	explicitAfter := messaging.DivergenceMetrics.ExplicitRoutes()
	derivedAfter := messaging.DivergenceMetrics.DerivedRoutes()

	require.Greater(t, explicitAfter, explicitBefore,
		"DEF-142 P3: conversation_ref must set asserted=true so explicit_routes increments")
	require.Equal(t, derivedBefore, derivedAfter,
		"DEF-142 P3: conversation_ref must NOT increment derived_routes")
}

// ---------------------------------------------------------------------------
// ELEVATED CONSTRAINT (DEF-142 review): ResolveContext.ProjectID comes from
// the authenticated agent (agent.ProjectID), not from the request body.
//
// Disclosure concern: Resolve errors (including ambiguity) carry conversation
// UUIDs and surfaces. If rctx.ProjectID came from the body, those errors
// would be an enumeration oracle for conversations in any project the caller
// names. rctx.ProjectID is the containment boundary for what P1's ambiguity
// error can disclose.
// ---------------------------------------------------------------------------

func TestDEF142_G1_ResolveContext_ProjectFromAuth_NotBody(t *testing.T) {
	srv, s, _, agent, user := def138Setup(t)
	ctx := context.Background()

	// Create a SECOND project with a group conversation that should be
	// invisible to the agent.
	foreignProject := &store.Project{
		ID:   tid("d142-foreign-project"),
		Name: "d142-foreign-project",
		Slug: "d142-foreign-project",
	}
	require.NoError(t, s.CreateProject(ctx, foreignProject))

	foreignConv := &store.Conversation{
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + foreignProject.ID + ":foreign-secret",
		ProjectID:   &foreignProject.ID,
		DriftState:  "active",
		DisplayName: "foreign-secret",
	}
	_, err := s.UpsertConversationByExternalRef(ctx, foreignConv)
	require.NoError(t, err)

	// The request body carries a project_id naming the FOREIGN project.
	// This is the competing value: two candidate sources for ProjectID,
	// and the authenticated one (agent.ProjectID) must win. If a future
	// change sources rctx.ProjectID from the body when present, the
	// foreign thread resolves and the error changes — that is the
	// provenance violation this test exists to catch.
	rawBody := []byte(`{
		"recipient":        "user:` + user.Email + `",
		"msg":              "probing foreign project",
		"conversation_ref": "#foreign-secret",
		"project_id":       "` + foreignProject.ID + `"
	}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/outbound-message",
		bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: agent.ID},
		ProjectID: agent.ProjectID,
	}}))

	rr := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(rr, req, agent.ID)

	// The thread does not exist in the agent's project → collapsed error.
	// The response must NOT leak the foreign project's conversation details,
	// the reason, or distinguish this from not-found (AC-3).
	require.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "could not be resolved",
		"foreign project threads must get the same generic error")
	assert.NotContains(t, rr.Body.String(), foreignProject.ID,
		"foreign project ID must never appear in the error response")
	assert.NotContains(t, rr.Body.String(), "foreign-secret",
		"foreign conversation details must not appear in the error response")
}

// ---------------------------------------------------------------------------
// DEF-142 AC-3: "not-found" and "not-a-participant" produce BYTE-IDENTICAL
// response bodies. A caller must not be able to distinguish "does not exist"
// from "exists but I'm not allowed".
// ---------------------------------------------------------------------------

func TestDEF142_AC3_NotFound_vs_NotParticipant_ByteIdentical(t *testing.T) {
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()

	// Create a direct DM between two OTHER principals. The sending agent
	// (def138-agent) is NOT a participant.
	otherAgentID := tid("d142-ac3-other-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        otherAgentID,
		Name:      "d142-ac3-other",
		Slug:      "d142-ac3-other",
		ProjectID: project.ID,
		Phase:     "running",
	}))
	otherUserID := tid("d142-ac3-other-user")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          otherUserID,
		Email:       "d142-other@example.com",
		DisplayName: "Other User",
	}))

	dmKey, err := messages.DMConversationKey("agent", otherAgentID, "user", otherUserID)
	require.NoError(t, err)

	dmConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
		DriftState:  "active",
		// ProjectID intentionally nil — DMs are global.
	})
	require.NoError(t, err)

	// Case 1: conv:<uuid> that does not exist.
	nonexistentUUID := "00000000-dead-beef-0000-000000000001"
	rr1 := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"probing nonexistent", "conv:"+nonexistentUUID)
	require.Equal(t, http.StatusBadRequest, rr1.Code)

	// Case 2: conv:<uuid> naming a DIRECT conversation the sender is not
	// party to. Resolve finds it, checkPostResolutionAuth returns
	// "not-a-participant", handler collapses to the same generic error.
	rr2 := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"probing someone elses DM", "conv:"+dmConv.ID)
	require.Equal(t, http.StatusBadRequest, rr2.Code)

	// AC-3: the two bodies must be BYTE-IDENTICAL. "Both fail" does not
	// test the property — the bodies must carry no distinguishing text.
	body1 := rr1.Body.String()
	body2 := rr2.Body.String()
	require.Equal(t, body1, body2,
		"AC-3: not-found and not-a-participant responses must be byte-identical.\n"+
			"  not-found body:         %s\n"+
			"  not-a-participant body:  %s",
		body1, body2)

	// Sanity: the collapsed message is present, not an empty body.
	assert.Contains(t, body1, "could not be resolved")
}

// TestDEF142_AC3_NotParticipant_IncludesMemberErrorAndRemedy pins that when an
// agent sends to conv:<id> for a conversation it is not a member of, the Hub's
// collapsed 400 error tells the caller they are not a member of the
// conversation (or it does not exist) and suggests messaging by name instead,
// while staying byte-identical to a nonexistent conversation UUID.
func TestDEF142_AC3_NotParticipant_IncludesMemberErrorAndRemedy(t *testing.T) {
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()

	otherAgentID := tid("d142-member-err-other-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        otherAgentID,
		Name:      "d142-member-err-other",
		Slug:      "d142-member-err-other",
		ProjectID: project.ID,
		Phase:     "running",
	}))
	otherUserID := tid("d142-member-err-other-user")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          otherUserID,
		Email:       "d142-member-err-other@example.com",
		DisplayName: "Other User",
	}))

	dmKey, err := messages.DMConversationKey("agent", otherAgentID, "user", otherUserID)
	require.NoError(t, err)

	dmConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
		DriftState:  "active",
	})
	require.NoError(t, err)

	rrNotMember := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"hello to foreign dm", "conv:"+dmConv.ID)
	require.Equal(t, http.StatusBadRequest, rrNotMember.Code)

	var errResp struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rrNotMember.Body.Bytes(), &errResp))
	assert.Equal(t, ErrCodeInvalidRequest, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "not a member of this conversation")
	assert.Contains(t, errResp.Error.Message, "@<agent-name>")

	// Anti-oracle parity: a nonexistent UUID still gets the exact same body.
	rrMissing := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"hello to missing conv", "conv:00000000-dead-beef-0000-000000000042")
	require.Equal(t, http.StatusBadRequest, rrMissing.Code)
	assert.Equal(t, rrMissing.Body.String(), rrNotMember.Body.String())
}

// ---------------------------------------------------------------------------
// DEF-142 AC-3 allowlist: disclosableResolutionReason must be the single
// artefact every ResolutionError reason passes through. Unknown reasons
// — including any future reason — collapse by default.
// ---------------------------------------------------------------------------

func TestDEF142_AC3_DisclosableResolutionReason(t *testing.T) {
	tests := []struct {
		reason string
		want   bool
	}{
		{"ambiguous", true},
		{"no-shared-project", true},
		{"not-found", false},
		{"not-a-participant", false},
		{"boundary-violation", false},
		{"some-future-reason", false},
		{"", false},
	}
	for _, tt := range tests {
		name := tt.reason
		if name == "" {
			name = "(empty)"
		}
		t.Run(name, func(t *testing.T) {
			got := disclosableResolutionReason(tt.reason)
			require.Equal(t, tt.want, got,
				"disclosableResolutionReason(%q) = %v, want %v",
				tt.reason, got, tt.want)
		})
	}
}

// ---------------------------------------------------------------------------
// DEF-142 AC-3 end-to-end: a known-collapsed reason ("not-found") produces
// the generic "could not be resolved" body through the actual handler.
// ---------------------------------------------------------------------------

func TestDEF142_AC3_KnownReason_CollapsedEndToEnd(t *testing.T) {
	srv, _, project, agent, user := def138Setup(t)

	// Post a request that produces a known-collapsed reason (not-found).
	nonexistentUUID := "00000000-dead-beef-0000-000000000099"
	rr := postOutboundWithRef(t, srv, project.ID, agent.ID, user.Email,
		"baseline", "conv:"+nonexistentUUID)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "could not be resolved",
		"collapsed body must contain the generic message")
	assert.NotContains(t, rr.Body.String(), "not found",
		"collapsed body must NOT contain the reason-specific text")
}

// ---------------------------------------------------------------------------
// DEF-142 AC-6: A reference that resolves to a NEWLY CREATED conversation
// (resolve-or-create) must still pass through the DEF-138 authorization
// block. Resolve exempts Created==true from its own post-resolution
// check, so the DEF-138 block is the only gate.
//
// Uses @email (not @agent-slug) because @agent-slug creates an
// agent↔agent DM which routes through the DEF-164 agent delivery path.
// See the companion test TestDEF164_AtAgentSlug_DeliversToAgent below
// for @agent-slug coverage.
// ---------------------------------------------------------------------------

func TestDEF142_AC6_ResolveOrCreate_EmailRef_FlowsThroughDEF138Auth(t *testing.T) {
	srv, _, project, agent, user := def141BrokerSetup(t)

	// Snapshot counters. The DEF-138 block sets asserted=true, which the
	// broker routes through the explicit path.
	explicitBefore := messaging.DivergenceMetrics.ExplicitRoutes()

	// Send via @email with NO explicit recipient — the conversation IS
	// the address (DEF-160 ruling). Resolve creates a new agent↔user DM
	// (Created==true), skips its own post-resolution auth, promotes to
	// req.ConversationID, and the DEF-138 block authorizes + sets
	// asserted=true. DEF-152 derives the recipient from the DM key
	// (the other participant is a user → passes).
	rr := postOutboundRefOnly(t, srv, project.ID, agent.ID,
		"hello via email ref", "@"+user.Email)
	require.Equal(t, http.StatusOK, rr.Code,
		"AC-6: @email resolve-or-create should authorize and deliver: %s",
		rr.Body.String())

	// Give async broker delivery time to complete.
	time.Sleep(200 * time.Millisecond)

	// explicit_routes must increment — proving the message went through
	// the DEF-138 authorization block with asserted=true.
	explicitAfter := messaging.DivergenceMetrics.ExplicitRoutes()
	require.Greater(t, explicitAfter, explicitBefore,
		"AC-6: @email resolve-or-create must flow through DEF-138 auth "+
			"(explicit_routes should increment)")
}

// ---------------------------------------------------------------------------
// DEF-164: @agent-slug resolves via resolveAgentDM and creates an
// agent↔agent DM. The outbound endpoint now delivers agent-to-agent
// messages through the agent message path (persist + broker dispatch),
// instead of rejecting with "non-user addressee".
//
// This test verifies that @agent-slug on the outbound endpoint succeeds
// and the message is persisted with the correct sender/recipient.
// ---------------------------------------------------------------------------

func TestDEF164_AtAgentSlug_DeliversToAgent(t *testing.T) {
	srv, s, project, agent, _ := def141BrokerSetup(t)
	ctx := context.Background()

	brokerID := tid("d164-broker")
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "d164-broker",
		Slug:   "d164-broker",
		Status: store.BrokerStatusOnline,
	}))
	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	targetAgent := &store.Agent{
		ID:              tid("d164-target-agent"),
		Name:            "d164-target-agent",
		Slug:            "d164-target-agent",
		ProjectID:       project.ID,
		Phase:           "running",
		RuntimeBrokerID: brokerID,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	// @agent-slug with no recipient → resolveAgentDM → agent↔agent DM →
	// DEF-164 routes to agent delivery path → 200 OK.
	rr := postOutboundRefOnly(t, srv, project.ID, agent.ID,
		"hello agent", "@"+targetAgent.Slug)
	require.Equal(t, http.StatusOK, rr.Code,
		"DEF-164: @agent-slug on outbound endpoint must succeed: %s",
		rr.Body.String())

	// Verify the mock dispatcher was actually invoked for the target agent,
	// not merely that persistence succeeded. Dispatch (agent_dm_operation.go
	// step 11) runs synchronously before the HTTP response is written, so no
	// wait is needed.
	dispatched := dispatcher.getMessages()
	require.Len(t, dispatched, 1, "dispatcher must be invoked exactly once")
	assert.Equal(t, targetAgent.Slug, dispatched[0].agentSlug,
		"dispatched message must target the resolved agent")
	assert.Equal(t, "hello agent", dispatched[0].msg,
		"dispatched message text must match the outbound request")

	// Verify the response contains a message_id and correct recipient.
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.NotEmpty(t, resp["message_id"], "response must include message_id")
	require.Equal(t, "agent:"+targetAgent.Slug, resp["recipient"],
		"recipient must be the target agent")

	// Verify the message was persisted with correct sender/recipient.
	msgID, ok := resp["message_id"].(string)
	require.True(t, ok, "message_id must be a string")
	storedMsg, err := s.GetMessage(ctx, msgID)
	require.NoError(t, err, "persisted message must be retrievable")
	assert.Equal(t, "agent:"+agent.Slug, storedMsg.Sender,
		"sender must be the sending agent")
	assert.Equal(t, "agent:"+targetAgent.Slug, storedMsg.Recipient,
		"recipient must be the target agent")
	assert.Equal(t, targetAgent.ID, storedMsg.RecipientID,
		"recipient_id must be the target agent's ID")
	assert.NotEmpty(t, storedMsg.ConversationID,
		"message must be attributed to a conversation")
}

// ---------------------------------------------------------------------------
// DEF-164: agent-to-agent DM conversation is created with correct DM key
// format and both participants exist.
// ---------------------------------------------------------------------------

func TestDEF164_AtAgentSlug_DMConversationCreated(t *testing.T) {
	srv, s, project, agent, _ := def141BrokerSetup(t)
	ctx := context.Background()

	brokerID := tid("d164-dm-broker")
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "d164-dm-broker",
		Slug:   "d164-dm-broker",
		Status: store.BrokerStatusOnline,
	}))
	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	targetAgent := &store.Agent{
		ID:              tid("d164-dm-target"),
		Name:            "d164-dm-target",
		Slug:            "d164-dm-target",
		ProjectID:       project.ID,
		Phase:           "running",
		RuntimeBrokerID: brokerID,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	rr := postOutboundRefOnly(t, srv, project.ID, agent.ID,
		"dm conv test", "@"+targetAgent.Slug)
	require.Equal(t, http.StatusOK, rr.Code,
		"delivery must succeed: %s", rr.Body.String())

	// Verify the mock dispatcher was actually invoked for the target agent,
	// not merely that persistence succeeded.
	dispatched := dispatcher.getMessages()
	require.Len(t, dispatched, 1, "dispatcher must be invoked exactly once")
	assert.Equal(t, targetAgent.Slug, dispatched[0].agentSlug,
		"dispatched message must target the resolved agent")

	// Verify the DM conversation was created with correct key format.
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	msgID := resp["message_id"].(string)
	storedMsg, err := s.GetMessage(ctx, msgID)
	require.NoError(t, err)

	// The conversation must exist and have the correct DM key.
	require.NotEmpty(t, storedMsg.ConversationID, "message must have a conversation_id")
	conv, err := s.GetConversation(ctx, storedMsg.ConversationID)
	require.NoError(t, err, "conversation must exist")
	assert.Equal(t, "direct", conv.Kind, "agent-to-agent DM must be kind=direct")
	assert.Contains(t, conv.ExternalRef, "dm:agent:",
		"DM key must use the dm:agent: format")

	// Both agent IDs must appear in the DM key.
	assert.Contains(t, conv.ExternalRef, agent.ID,
		"DM key must contain the sender agent ID")
	assert.Contains(t, conv.ExternalRef, targetAgent.ID,
		"DM key must contain the target agent ID")
}

// ---------------------------------------------------------------------------
// DEF-164: non-existent target agent returns appropriate error.
// ---------------------------------------------------------------------------

func TestDEF164_AtAgentSlug_NonExistentTarget(t *testing.T) {
	srv, _, project, agent, _ := def138Setup(t)

	// @nonexistent-agent → resolveAgentDM fails to find the agent →
	// resolution error.
	rr := postOutboundRefOnly(t, srv, project.ID, agent.ID,
		"hello ghost", "@nonexistent-agent-xyz")
	require.NotEqual(t, http.StatusOK, rr.Code,
		"non-existent target agent must not succeed")
}

// ---------------------------------------------------------------------------
// DEF-142 AC-7 / P6: Drive the CLI reference path against a REAL pkg/hub
// mux, not a mock. The value of this test is its wiring: it must fail if
// the route or the handler is absent.
//
// The request goes through srv.Handler().ServeHTTP() → mux → project
// routes → agent action dispatch → handleAgentOutboundMessage →
// conversation_ref resolution via Resolve(). If ANY link in that chain
// is removed, this test returns non-200.
// ---------------------------------------------------------------------------

func TestDEF142_AC7_ConversationRef_ThroughRealMux(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   tid("d142-ac7-project"),
		Name: "d142-ac7-project",
		Slug: "d142-ac7-project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	user := &store.User{
		ID:          tid("d142-ac7-user"),
		Email:       "d142-ac7@example.com",
		DisplayName: "AC7 User",
	}
	require.NoError(t, s.CreateUser(ctx, user))

	agent := &store.Agent{
		ID:        tid("d142-ac7-agent"),
		Name:      "d142-ac7-agent",
		Slug:      "d142-ac7-agent",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	// Mint a real agent JWT — the outbound-message handler requires agent
	// auth (GetAgentIdentityFromContext), not user/dev auth.
	agentToken := srv.generateRecordedAgentToken(t,
		agent.ID, project.ID, ScopesForRole(AgentRoleBaseline), nil)

	// Create a group conversation the agent's project owns.
	conv := &store.Conversation{
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + project.ID + ":d142-ac7-thread",
		ProjectID:   &project.ID,
		DriftState:  "active",
		DisplayName: "d142-ac7-thread",
	}
	createdConv, err := s.UpsertConversationByExternalRef(ctx, conv)
	require.NoError(t, err)

	// Build the request with conversation_ref — this is what the CLI sends
	// after P5: conversation_ref in the outbound message request body.
	body, _ := json.Marshal(OutboundMessageRequest{
		Recipient:       "user:" + user.Email,
		Msg:             "hello through real mux",
		ConversationRef: "#d142-ac7-thread",
	})
	// Use the direct agent endpoint — this is the path the CLI's
	// SendOutboundMessage hits when SCION_AGENT_NAME is set.
	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/agents/"+agent.ID+"/outbound-message",
		bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+agentToken)

	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)

	// The request traverses the FULL mux chain:
	// mux → guarded (agent JWT auth) → handleAgentRoute →
	// handleAgentAction (selfAccess=true for outbound-message) →
	// handleAgentOutboundMessage → Resolve(conversation_ref) →
	// DEF-138 auth → message dispatch.
	//
	// If any of these are missing, the status code changes:
	// - route absent       → 404
	// - handler absent     → 404 (action not found)
	// - resolve absent     → conversation_ref is ignored, ConversationID
	//                        remains empty, derivation path runs instead
	// - auth absent        → 401 or 403
	if rr.Code != http.StatusOK {
		t.Fatalf("AC-7: expected 200 through real mux, got %d: %s",
			rr.Code, strings.TrimSpace(rr.Body.String()))
	}

	// Mandatory mutation catch: verify the message was routed to the GROUP
	// conversation that conversation_ref resolved, NOT to a DM that the
	// derivation path would silently create if the Resolve block were absent.
	var resp struct {
		MessageID string `json:"message_id"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp),
		"response must be valid JSON with message_id")
	require.NotEmpty(t, resp.MessageID, "response must include message_id")

	storedMsg, err := s.GetMessage(ctx, resp.MessageID)
	require.NoError(t, err, "stored message must be retrievable")

	// The stored message's conversation_id must match the group conversation
	// created above. If the Resolve block is removed, the derivation path
	// creates a DM between agent and user — a different conversation_id.
	require.Equal(t, createdConv.ID, storedMsg.ConversationID,
		"AC-7 mutation catch: message must land in the group conversation "+
			"(resolved via conversation_ref), not in a DM (derivation fallback). "+
			"If this fails after removing the Resolve block, that is the expected red.")
}
