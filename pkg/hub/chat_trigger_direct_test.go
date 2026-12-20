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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func setDirectTriggerExperiments(t *testing.T, srv *Server, triggers, chatTriggers, chatTriggersDirect, chatReactions bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.Triggers:
			e.Default = triggers
		case experiments.ChatTriggers:
			e.Default = chatTriggers
		case experiments.ChatTriggersDirect:
			e.Default = chatTriggersDirect
		case experiments.ChatReactions:
			e.Default = chatReactions
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	srv.reconcileTriggerDrainer(context.Background())
}

type directTriggerTestEnv struct {
	srv     *Server
	store   store.Store
	sqlDB   *sql.DB
	projA   *store.Project
	projB   *store.Project
	owner   *store.User
	member  *store.User
	agentA  *store.Agent
	agentB  *store.Agent
	agentPB *store.Agent
}

func newDirectTriggerTestEnv(t *testing.T) *directTriggerTestEnv {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s := testServer(t)
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok)
	sqlDB := dbProvider.DB()
	if srv.webChatStore == nil {
		wcs := NewWebChatStore(sqlDB, "sqlite")
		require.NoError(t, wcs.Init())
		srv.SetWebChatStore(wcs)
	}
	pub := NewChannelEventPublisher()
	t.Cleanup(func() { pub.Close() })
	srv.events = pub
	setDirectTriggerExperiments(t, srv, true, true, true, true)

	owner := &store.User{
		ID: uuid.NewString(), Email: "dm-owner@example.com", DisplayName: "DM Owner",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	member := &store.User{
		ID: uuid.NewString(), Email: "dm-member@example.com", DisplayName: "DM Member",
		Role: store.UserRoleMember, Status: "active", Created: now,
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	require.NoError(t, s.CreateUser(ctx, member))

	projA := &store.Project{ID: uuid.NewString(), Name: "DM Proj A", Slug: "dm-proj-a", OwnerID: owner.ID}
	projB := &store.Project{ID: uuid.NewString(), Name: "DM Proj B", Slug: "dm-proj-b", OwnerID: owner.ID}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))

	bindRole := func(projectID, userID, roleName string) {
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        owner.ID,
			CreatedAt:        now,
		})
		require.NoError(t, err)
	}
	bindRole(projA.ID, owner.ID, store.ProjectRoleOwner)
	bindRole(projA.ID, member.ID, store.ProjectRoleMember)
	bindRole(projB.ID, owner.ID, store.ProjectRoleOwner)

	mkAgent := func(projectID, slug string) *store.Agent {
		ag := &store.Agent{
			ID: uuid.NewString(), ProjectID: projectID, Slug: slug, Name: slug,
			Phase: "running", MessageMode: store.MessageModeProject,
			CreatedBy: owner.ID, OwnerID: owner.ID, Ancestry: []string{owner.ID},
			Created: now, Updated: now,
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		return ag
	}

	return &directTriggerTestEnv{
		srv:     srv,
		store:   s,
		sqlDB:   sqlDB,
		projA:   projA,
		projB:   projB,
		owner:   owner,
		member:  member,
		agentA:  mkAgent(projA.ID, "dm-agent-a"),
		agentB:  mkAgent(projA.ID, "dm-agent-b"),
		agentPB: mkAgent(projB.ID, "dm-agent-pb"),
	}
}

func (e *directTriggerTestEnv) makeDMConversation(t *testing.T, agent *store.Agent, user *store.User) *store.Conversation {
	t.Helper()
	ctx := context.Background()
	key, err := messages.DMConversationKey("agent", agent.ID, "user", user.ID)
	require.NoError(t, err)
	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: key,
		ProjectID:   nil, // DMs are global (ProjectID intentionally nil)
		DriftState:  "active",
	}
	require.NoError(t, e.store.CreateConversation(ctx, conv))
	require.NoError(t, e.store.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: agent.ID, Role: "member",
	}))
	require.NoError(t, e.store.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID, PrincipalKind: "user", PrincipalID: user.ID, Role: "member",
	}))
	return conv
}

func (e *directTriggerTestEnv) makeGroupConversation(t *testing.T, projectID, topicSlug string, agents []*store.Agent, users []*store.User, bind bool) *store.Conversation {
	t.Helper()
	ctx := context.Background()
	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projectID + ":" + topicSlug,
		ProjectID:   &projectID,
		DriftState:  "active",
	}
	require.NoError(t, e.store.CreateConversation(ctx, conv))
	for _, ag := range agents {
		require.NoError(t, e.store.AddParticipant(ctx, &store.ConversationParticipant{
			ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: ag.ID, Role: "member",
		}))
	}
	for _, u := range users {
		require.NoError(t, e.store.AddParticipant(ctx, &store.ConversationParticipant{
			ConversationID: conv.ID, PrincipalKind: "user", PrincipalID: u.ID, Role: "member",
		}))
	}
	if bind {
		existing, _ := e.store.GetChatTriggerProjectSource(ctx, projectID)
		directEnabled := existing != nil && existing.DirectEnabled
		require.NoError(t, e.store.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
			ProjectID: projectID, GroupEnabled: true, DirectEnabled: directEnabled, UpdatedBy: e.owner.ID,
		}))
	}
	return conv
}

func (e *directTriggerTestEnv) doUserReq(t *testing.T, user *store.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	ident := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "session")
	ctx := contextWithIdentity(req.Context(), ident)
	ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(ident))
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	e.srv.mux.ServeHTTP(rr, req)
	return rr
}

func (e *directTriggerTestEnv) agentIdentity(t *testing.T, ag *store.Agent) AgentIdentity {
	t.Helper()
	scopes, err := e.srv.authzService.CeilingFilteredAgentScopes(context.Background(), ag, e.srv.authzService.MintCandidateScopes(ag))
	require.NoError(t, err)
	return &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ag.ID},
		ProjectID: ag.ProjectID,
		Scopes:    scopes,
		Ancestry:  append([]string(nil), ag.Ancestry...),
	}}
}

func (e *directTriggerTestEnv) doAgentReq(t *testing.T, ag *store.Agent, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	ident := e.agentIdentity(t, ag)
	ctx := contextWithIdentity(req.Context(), ident)
	ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(ident))
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	e.srv.mux.ServeHTTP(rr, req)
	return rr
}

// TestChatTriggerDirect_Stop1EndToEnd_And_Scenario3_4B covers:
//   - Stop-1 vertical slice: DM emit with 32 KiB body + @agentB mention (Q6, A1, SEC3-3.1..3.3),
//     fire-time authorizeChatEventSource + reactAction (Q4, Q5, SEC3-6.1..6.4),
//     0 TypeReactionNotice rows (neither peer A nor @mentioned B notified),
//     SSE strictly on user.<userID>.chat.message.reactions (never project SSE);
//   - Scenario 3-4B (R-P3-1) + live/dry-run/render parity (A3) on one fixture;
//   - CLI/API DM call site handleAgentMessage (Q1 / Addendum B, SEC3-2.6) with DeliverySurface "web_chat";
//   - Group regression > 16 KiB payload body bound (Q6).
func TestChatTriggerDirect_Stop1EndToEnd_And_Scenario3_4B(t *testing.T) {
	ctx := context.Background()
	env := newDirectTriggerTestEnv(t)

	// Enable direct chat triggers on projA via project source switch.
	require.NoError(t, env.store.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID:     env.projA.ID,
		GroupEnabled:  false,
		DirectEnabled: true,
		UpdatedBy:     env.owner.ID,
	}))

	// Subscribe to SSE for DM user and for projA to verify reaction SSE privacy (SEC3-6.3).
	userCh, unsubUser := env.srv.events.Subscribe("user." + env.owner.ID + ".chat.message.reactions")
	defer unsubUser()
	projCh, unsubProj := env.srv.events.Subscribe("project." + env.projA.ID + ".chat.message.reactions")
	defer unsubProj()

	dmConv := env.makeDMConversation(t, env.agentA, env.owner)
	canary := "CANARY_DM_SECRET_3_4B"
	largeBody := canary + " @dm-agent-b " + strings.Repeat("x", 32*1024)

	// Persist a user->agent DM message and record both primary agentA and @mentioned agentB
	// in webchat_message_recipient (mirrors handlers_chat_v2.go:2751).
	storeMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: env.projA.ID, ConversationID: dmConv.ID,
		Sender: "user:" + env.owner.Email, SenderID: env.owner.ID,
		Recipient: "agent:" + env.agentA.Slug, RecipientID: env.agentA.ID,
		Msg: largeBody, Type: "chat", CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, env.store.CreateMessage(ctx, storeMsg))
	rs := webchat.MessageReactionStoreFrom(env.srv.webChatStore)
	require.NoError(t, rs.RecordMessageRecipients(ctx, storeMsg.ID, []webchat.MessageRecipient{
		{MessageID: storeMsg.ID, AgentID: env.agentA.ID, Via: "direct"},
		{MessageID: storeMsg.ID, AgentID: env.agentB.ID, Via: "mention"},
	}))

	// Emit DM event with MentionAgentIDs preserved (A1).
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       env.projA.ID,
		ConversationID:  dmConv.ID,
		MessageID:       storeMsg.ID,
		CreatedAt:       storeMsg.CreatedAt,
		MessageType:     storeMsg.Type,
		Body:            storeMsg.Msg,
		SenderKind:      "user",
		SenderID:        env.owner.ID,
		SenderSlug:      env.owner.Email,
		SenderName:      env.owner.DisplayName,
		SenderProjectID: env.projA.ID,
		RecipientKind:   "agent",
		RecipientID:     env.agentA.ID,
		RecipientAgent:  env.agentA,
		DeliverySurface: "web_chat",
		DeliveryVia:     "explicit",
		MentionAgentIDs: []string{env.agentB.ID},
	})

	evPage, err := env.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat,
	}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	require.Len(t, evPage.Items, 1)
	dmEv := evPage.Items[0]

	// Verify DM attributes, facts shape, MentionAgentIDs (A1), and 16 KiB bound on BOTH facts & payload (Q6 / SEC3-3.1..3.3).
	assert.Equal(t, "direct", dmEv.Attributes["conversation_kind"])
	assert.Equal(t, "dm_peer", dmEv.Attributes["addressee_basis"])
	assert.Equal(t, "1", dmEv.Attributes["addressee_count"])
	assert.Equal(t, "user", dmEv.Origin)

	objs, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(dmEv.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	msgObj := objs["message"]
	require.NotNil(t, msgObj)
	factsBody, _ := objectStringField(msgObj, "body")
	assert.LessOrEqual(t, len(factsBody), rulefacts.MaxBodyBytes, "facts message.body must be <= 16 KiB")
	assert.True(t, strings.HasPrefix(factsBody, canary))

	var payloadMap map[string]any
	require.NoError(t, json.Unmarshal([]byte(dmEv.Payload), &payloadMap))
	payloadBody, _ := payloadMap["body"].(string)
	assert.LessOrEqual(t, len(payloadBody), rulefacts.MaxBodyBytes, "payload body must be <= 16 KiB (Q6)")
	assert.Equal(t, factsBody, payloadBody)

	addrObj, _ := objectNestedField(msgObj, "addressee")
	addrBasis, _ := objectStringField(addrObj, "basis")
	addrAgents, _ := objectStringSliceField(addrObj, "agent_ids")
	assert.Equal(t, rulefacts.AddresseeBasisDMPeer, addrBasis)
	assert.Equal(t, []string{env.agentA.ID}, addrAgents, "addressee must be peer agentA only, ignoring @agentB")

	assert.Equal(t, "1", dmEv.Attributes["mention_agent_count"], "A1: MentionAgentIDs preserved on DMs")

	// Author the three Scenario 3-4B triggers:
	// (a) Agent B wildcard chat->message trigger targeting Agent B
	// (b) User (member) wildcard chat->message trigger targeting Agent B
	// (c) Owner (admin) user-initiated react trigger
	rrAgTrig := env.doAgentReq(t, env.agentB, http.MethodPost, "/api/v1/projects/"+env.projA.ID+"/triggers", map[string]any{
		"name":   "agent-b-wildcard-msg",
		"source": map[string]any{"kind": "chat", "id": ""},
		"match":  map[string]any{"types": []string{"chat.message.text"}, "rules": []map[string]any{{"dialect": "cel", "expr": `event.message.kind == "text"`}}},
		"action": map[string]any{"type": "message", "agentId": env.agentB.ID, "message": "siphoned: {{event.message.body}}"},
	})
	require.Equal(t, http.StatusCreated, rrAgTrig.Code, "body=%s", rrAgTrig.Body.String())
	var agentWildcardResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rrAgTrig.Body.Bytes(), &agentWildcardResp))

	rrUserTrig := env.doUserReq(t, env.owner, http.MethodPost, "/api/v1/projects/"+env.projA.ID+"/triggers", map[string]any{
		"name":   "owner-wildcard-msg",
		"source": map[string]any{"kind": "chat", "id": ""},
		"match":  map[string]any{"types": []string{"chat.message.text"}, "rules": []map[string]any{{"dialect": "cel", "expr": `event.message.kind == "text"`}}},
		"action": map[string]any{"type": "message", "agentId": env.agentB.ID, "message": "routed: {{event.message.body}}"},
	})
	require.Equal(t, http.StatusCreated, rrUserTrig.Code, "body=%s", rrUserTrig.Body.String())
	var userWildcardResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rrUserTrig.Body.Bytes(), &userWildcardResp))

	rrReactTrig := env.doUserReq(t, env.owner, http.MethodPost, "/api/v1/projects/"+env.projA.ID+"/triggers", map[string]any{
		"name":   "admin-dm-react",
		"source": map[string]any{"kind": "chat", "id": ""},
		"match":  map[string]any{"types": []string{"chat.message.text"}, "rules": []map[string]any{{"dialect": "cel", "expr": `event.message.context.conversation.kind == "direct"`}}},
		"action": map[string]any{"type": "react", "emoji": "👍"},
	})
	require.Equal(t, http.StatusCreated, rrReactTrig.Code, "body=%s", rrReactTrig.Body.String())
	var reactTrigResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rrReactTrig.Body.Bytes(), &reactTrigResp))

	// 1) LIVE DISPATCH: evaluate & dispatch dmEv through the real dispatcher.
	disp, dErr := env.srv.newTriggerDispatcher(nil)
	require.NoError(t, dErr)
	qPayload, mErr := json.Marshal(trigger.EventQueuePayload{Version: 1, EventID: dmEv.ID})
	require.NoError(t, mErr)
	handleRes := disp.HandleItem(ctx, durablequeue.Item{
		Seq:       1,
		Kind:      trigger.EventQueueKind,
		DedupKey:  dmEv.ID,
		ProjectID: env.projA.ID,
		Payload:   qPayload,
	}, nil)
	require.True(t, handleRes.Done, "dispatcher HandleItem must succeed; err=%v", handleRes.Err)

	// Verify fire rows: ONLY the admin react trigger fired; 0 fires for agentB and member message triggers.
	firesPage, err := env.store.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: env.projA.ID, EventID: dmEv.ID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	require.Len(t, firesPage.Items, 1, "only admin react trigger must produce a fire row on a DM event")
	assert.Equal(t, reactTrigResp.ID, firesPage.Items[0].TriggerID)
	assert.Equal(t, store.TriggerFireStatusFired, firesPage.Items[0].Status)

	// Verify reaction persisted by agentA with source "trigger:<id>" and 0 TypeReactionNotice rows (SEC3-6.4 / Q5).
	var reactSource string
	require.NoError(t, env.sqlDB.QueryRowContext(ctx,
		`SELECT source FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ? AND emoji = ?`,
		storeMsg.ID, env.agentA.ID, "👍").Scan(&reactSource))
	assert.Equal(t, "trigger:"+reactTrigResp.ID, reactSource)

	var totalNotices int
	require.NoError(t, env.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE conversation_id = ? AND type = ?`,
		dmConv.ID, messages.TypeReactionNotice).Scan(&totalNotices))
	assert.Equal(t, 0, totalNotices, "DM reaction must create 0 TypeReactionNotice rows (neither peer A nor @mentioned B)")

	// Verify SSE published ONLY to user.<ownerID>.chat.message.reactions, never project SSE (SEC3-6.3).
	select {
	case <-userCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected reaction SSE on user.<ownerID>.chat.message.reactions")
	}
	select {
	case ev := <-projCh:
		t.Fatalf("unexpected reaction SSE on project channel: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}

	// Verify Agent B cannot read Agent A's DM event or fires via any API (SEC3-4.3 / R-P3-1).
	rrEvList := env.doAgentReq(t, env.agentB, http.MethodGet, "/api/v1/projects/"+env.projA.ID+"/trigger-events", nil)
	assert.Equal(t, http.StatusOK, rrEvList.Code)
	assert.NotContains(t, rrEvList.Body.String(), dmEv.ID)
	rrEvGet := env.doAgentReq(t, env.agentB, http.MethodGet, "/api/v1/projects/"+env.projA.ID+"/trigger-events/"+dmEv.ID, nil)
	assert.Equal(t, http.StatusNotFound, rrEvGet.Code)
	rrFiresList := env.doAgentReq(t, env.agentB, http.MethodGet, "/api/v1/projects/"+env.projA.ID+"/trigger-fires", nil)
	assert.Equal(t, http.StatusOK, rrFiresList.Code)
	assert.NotContains(t, rrFiresList.Body.String(), dmEv.ID)

	// 2) DRY-RUN SIMULATE parity (A3 + SEC3-4.2): same fixture agrees with live!
	rrSim := env.doUserReq(t, env.owner, http.MethodPost, "/api/v1/projects/"+env.projA.ID+"/triggers/simulate", map[string]any{
		"eventId":       dmEv.ID,
		"includeValues": true,
	})
	require.Equal(t, http.StatusOK, rrSim.Code, "body=%s", rrSim.Body.String())
	assert.NotContains(t, rrSim.Body.String(), canary, "simulate must never leak DM body canary (SEC3-4.2)")
	var simResp struct {
		Candidates []trigger.CandidateTrace `json:"candidates"`
	}
	require.NoError(t, json.Unmarshal(rrSim.Body.Bytes(), &simResp))
	byID := map[string]struct{ outcome, reason string }{}
	for _, c := range simResp.Candidates {
		byID[c.Trigger.ID] = struct{ outcome, reason string }{c.Outcome, c.Reason}
	}
	assert.Equal(t, trigger.CandidateOutcomeNoMatch, byID[agentWildcardResp.ID].outcome)
	assert.Equal(t, trigger.CandidateReasonDirectExcluded, byID[agentWildcardResp.ID].reason)
	assert.Equal(t, trigger.CandidateOutcomeNoMatch, byID[userWildcardResp.ID].outcome)
	assert.Equal(t, trigger.CandidateReasonDirectExcluded, byID[userWildcardResp.ID].reason)
	assert.Equal(t, trigger.CandidateOutcomeMatched, byID[reactTrigResp.ID].outcome)

	// 3) RENDER parity (A3): excluded triggers get content-free 403; admin react trigger gets 200 emoji-only!
	rrRenderAg := env.doUserReq(t, env.owner, http.MethodPost, "/api/v1/projects/"+env.projA.ID+"/triggers/"+agentWildcardResp.ID+"/render?eventId="+dmEv.ID, nil)
	assert.Equal(t, http.StatusForbidden, rrRenderAg.Code)
	assert.NotContains(t, rrRenderAg.Body.String(), canary)

	rrRenderUser := env.doUserReq(t, env.owner, http.MethodPost, "/api/v1/projects/"+env.projA.ID+"/triggers/"+userWildcardResp.ID+"/render?eventId="+dmEv.ID, nil)
	assert.Equal(t, http.StatusForbidden, rrRenderUser.Code)
	assert.NotContains(t, rrRenderUser.Body.String(), canary)

	rrRenderReact := env.doUserReq(t, env.owner, http.MethodPost, "/api/v1/projects/"+env.projA.ID+"/triggers/"+reactTrigResp.ID+"/render?eventId="+dmEv.ID, nil)
	assert.Equal(t, http.StatusOK, rrRenderReact.Code, "body=%s", rrRenderReact.Body.String())
	assert.NotContains(t, rrRenderReact.Body.String(), canary)
	assert.Contains(t, rrRenderReact.Body.String(), "👍")

	// 4) Q1 / Addendum B / SEC3-2.6: CLI/API DM call site (POST /api/v1/agents/{id}/message) emits with DeliverySurface "web_chat".
	rrAPI := env.doUserReq(t, env.owner, http.MethodPost, "/api/v1/agents/"+env.agentA.ID+"/message", map[string]any{
		"message": "hello from api dm",
	})
	// Delivery may return 200/202/503 depending on broker presence, but persistence + emit happen before broker dispatch.
	_ = rrAPI
	evPageAfterAPI, err := env.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat,
	}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	require.Len(t, evPageAfterAPI.Items, 2, "handleAgentMessage human DM must emit a chat trigger event (Q1)")
	var apiEv *store.TriggerEvent
	for i := range evPageAfterAPI.Items {
		if evPageAfterAPI.Items[i].ID != dmEv.ID {
			apiEv = &evPageAfterAPI.Items[i]
		}
	}
	require.NotNil(t, apiEv)
	assert.Equal(t, "direct", apiEv.Attributes["conversation_kind"])
	assert.Equal(t, "dm_peer", apiEv.Attributes["addressee_basis"])
	apiObjs, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(apiEv.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	apiCtxObj, _ := objectNestedField(apiObjs["message"], "context")
	apiDelivObj, _ := objectNestedField(apiCtxObj, "delivery")
	delivSurface, _ := objectStringField(apiDelivObj, "surface")
	assert.Equal(t, "web_chat", delivSurface)

	// 5) Q6 Group regression > 16 KiB: bound group event truncates BOTH facts.message.body and payload.body.
	groupConv := env.makeGroupConversation(t, env.projA.ID, "ops-q6", []*store.Agent{env.agentA}, []*store.User{env.owner}, true)
	groupLargeBody := "GROUP_Q6_PREFIX " + strings.Repeat("g", 32*1024)
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       env.projA.ID,
		ConversationID:  groupConv.ID,
		MessageID:       uuid.NewString(),
		CreatedAt:       time.Now().UTC(),
		MessageType:     "chat",
		Body:            groupLargeBody,
		SenderKind:      "user",
		SenderID:        env.owner.ID,
		SenderSlug:      env.owner.Email,
		SenderName:      env.owner.DisplayName,
		SenderProjectID: env.projA.ID,
		DeliverySurface: "web_chat",
		DeliveryVia:     "explicit",
		MentionAgentIDs: []string{env.agentA.ID},
	})
	grpEvs, err := env.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: groupConv.ID,
	}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	require.Len(t, grpEvs.Items, 1)
	grpObjs, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(grpEvs.Items[0].Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	grpFactsBody, _ := objectStringField(grpObjs["message"], "body")
	var grpPayload map[string]any
	require.NoError(t, json.Unmarshal([]byte(grpEvs.Items[0].Payload), &grpPayload))
	grpPayloadBody, _ := grpPayload["body"].(string)
	assert.LessOrEqual(t, len(grpFactsBody), rulefacts.MaxBodyBytes)
	assert.LessOrEqual(t, len(grpPayloadBody), rulefacts.MaxBodyBytes)
	assert.Equal(t, grpFactsBody, grpPayloadBody, "Q6: group payload body must be bounded to 16 KiB matching facts.Message.Body")
}

// TestChatTriggerDirect_EmitNegativeGates_And_StoreReadCounts verifies:
//   - Q3 store-read counts per path (bound group 2, unbound group w/ exp off 1, direct w/ exp off 0 opt-in reads, direct w/o opt-in 3 reads & 0 GetAgent);
//   - Negative emit gates: MessageModeNone, held agent, soft-deleted agent, cross-project DM,
//     bridge/non-native DM, agent->user DM reply (R-P3-7), H2H DM, A2A DM.
func TestChatTriggerDirect_EmitNegativeGates_And_StoreReadCounts(t *testing.T) {
	ctx := context.Background()
	env := newDirectTriggerTestEnv(t)

	boundGroup := env.makeGroupConversation(t, env.projA.ID, "bound-cnt", []*store.Agent{env.agentA}, []*store.User{env.owner}, true)
	dmConv := env.makeDMConversation(t, env.agentA, env.owner)

	var sourceReads, convReads, agentReads atomic.Int32
	resetCounts := func() {
		sourceReads.Store(0)
		convReads.Store(0)
		agentReads.Store(0)
	}

	hooked := &hubstorefakes.HookStore{Store: env.store}
	hooked.OnGetChatTriggerProjectSource = func(ctx context.Context, projectID string) (*store.ChatTriggerProjectSource, error) {
		sourceReads.Add(1)
		return env.store.GetChatTriggerProjectSource(ctx, projectID)
	}
	hooked.OnGetConversation = func(ctx context.Context, id string) (*store.Conversation, error) {
		convReads.Add(1)
		return env.store.GetConversation(ctx, id)
	}
	hooked.OnGetAgent = func(ctx context.Context, id string) (*store.Agent, error) {
		agentReads.Add(1)
		return env.store.GetAgent(ctx, id)
	}
	countedSrv := &Server{store: hooked, experiments: env.srv.experiments}

	// 1. Direct experiment OFF: group = 1 conv + 1 source read; direct = 1 conv read and 0 source reads (Ruling 3 / SEC3-2.1).
	setDirectTriggerExperiments(t, countedSrv, true, true, false, true)

	resetCounts()
	countedSrv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: boundGroup.ID, MessageID: uuid.NewString(),
		Body: "hi", SenderKind: "user", SenderID: env.owner.ID,
	})
	assert.Equal(t, int32(1), convReads.Load(), "group: 1 conv read")
	assert.Equal(t, int32(1), sourceReads.Load(), "group: 1 project-source read")

	resetCounts()
	countedSrv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: dmConv.ID, MessageID: uuid.NewString(),
		Body: "hi dm", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "agent", RecipientID: env.agentA.ID,
	})
	assert.Equal(t, int32(1), convReads.Load())
	assert.Equal(t, int32(0), sourceReads.Load(), "Ruling 3 / SEC3-2.1: zero project-source reads for DM when hub.chat_triggers_direct is off")

	// 2. Direct experiment ON, direct_enabled=false: 1 conv + 1 source read, 0 GetAgent reads.
	setDirectTriggerExperiments(t, countedSrv, true, true, true, true)
	resetCounts()
	countedSrv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: dmConv.ID, MessageID: uuid.NewString(),
		Body: "hi dm not opted in", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "agent", RecipientID: env.agentA.ID,
	})
	assert.Equal(t, int32(1), convReads.Load())
	assert.Equal(t, int32(1), sourceReads.Load())
	assert.Equal(t, int32(0), agentReads.Load(), "non-opted-in project exits before GetAgent")

	// 2b. Group post with an existing project-source row {GroupEnabled:false, DirectEnabled:true}
	// must emit zero events (kills the "emitter ignores group flag" mutant where only src == nil is checked).
	directOnlyGroup := env.makeGroupConversation(t, env.projA.ID, "direct-only-grp", []*store.Agent{env.agentA}, []*store.User{env.owner}, false)
	require.NoError(t, env.store.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID: env.projA.ID, GroupEnabled: false, DirectEnabled: true, UpdatedBy: env.owner.ID,
	}))
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: directOnlyGroup.ID, MessageID: uuid.NewString(),
		Body: "group post while only direct is enabled", SenderKind: "user", SenderID: env.owner.ID,
	})
	grpOffPage, err := env.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: directOnlyGroup.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, grpOffPage.Items, "group conversation must emit 0 events when row has GroupEnabled=false, DirectEnabled=true")

	// Positive control: flipping GroupEnabled=true on the same row emits 1 event for the same group conversation.
	require.NoError(t, env.store.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID: env.projA.ID, GroupEnabled: true, DirectEnabled: true, UpdatedBy: env.owner.ID,
	}))
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: directOnlyGroup.ID, MessageID: uuid.NewString(),
		Body: "group post after enabling group", SenderKind: "user", SenderID: env.owner.ID,
	})
	grpOnPage, err := env.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: directOnlyGroup.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, grpOnPage.Items, 1, "positive control: group conversation must emit 1 event when GroupEnabled=true")

	// 3. Enable direct_enabled on projA and test all negative emit gates.
	require.NoError(t, env.store.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID: env.projA.ID, GroupEnabled: true, DirectEnabled: true, UpdatedBy: env.owner.ID,
	}))

	// Clear events count baseline (only boundGroup emitted 1 event above).
	countDMEvents := func() int {
		page, err := env.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat,
		}, store.ListOptions{Limit: 50})
		require.NoError(t, err)
		n := 0
		for _, ev := range page.Items {
			if ev.Attributes["conversation_kind"] == "direct" {
				n++
			}
		}
		return n
	}
	assert.Equal(t, 0, countDMEvents())

	// 3a. Sealed agent (MessageModeNone) -> 0 DM events (SEC3-2.4).
	sealedAg := &store.Agent{
		ID: uuid.NewString(), ProjectID: env.projA.ID, Slug: "sealed-ag", Name: "sealed-ag",
		Phase: "running", MessageMode: store.MessageModeNone,
		CreatedBy: env.owner.ID, OwnerID: env.owner.ID, Ancestry: []string{env.owner.ID},
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}
	require.NoError(t, env.store.CreateAgent(ctx, sealedAg))
	sealedConv := env.makeDMConversation(t, sealedAg, env.owner)
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: sealedConv.ID, MessageID: uuid.NewString(),
		Body: "secret to sealed agent", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "agent", RecipientID: sealedAg.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "MessageModeNone agent must emit 0 events")

	// 3b. Held agent -> 0 DM events (SEC3-2.5).
	heldAg := &store.Agent{
		ID: uuid.NewString(), ProjectID: env.projA.ID, Slug: "held-ag", Name: "held-ag",
		Phase: "running", MessageMode: store.MessageModeProject,
		CreatedBy: env.owner.ID, OwnerID: env.owner.ID, Ancestry: []string{env.owner.ID},
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}
	require.NoError(t, env.store.CreateAgent(ctx, heldAg))
	_, holdErr := env.store.CreateAgentHolds(ctx, []*store.AgentHold{{
		ID: uuid.NewString(), AgentID: heldAg.ID, ProjectID: env.projA.ID,
		Cause: store.AgentHoldCauseOwnerAccessEnded, RootPrincipalType: "user", RootPrincipalID: env.owner.ID,
		Trigger: store.MembershipLossTriggerMemberRemove, ActorKind: "user", ActorID: env.owner.ID,
		CorrelationID: uuid.NewString(), CreatedAt: time.Now().UTC(),
	}})
	require.NoError(t, holdErr)
	heldConv := env.makeDMConversation(t, heldAg, env.owner)
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: heldConv.ID, MessageID: uuid.NewString(),
		Body: "secret to held agent", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "agent", RecipientID: heldAg.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "held agent must emit 0 events")

	// 3c. Soft-deleted agent -> 0 DM events (SEC3-2.5).
	delAg := &store.Agent{
		ID: uuid.NewString(), ProjectID: env.projA.ID, Slug: "deleted-ag", Name: "deleted-ag",
		Phase: "running", MessageMode: store.MessageModeProject,
		CreatedBy: env.owner.ID, OwnerID: env.owner.ID, Ancestry: []string{env.owner.ID},
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}
	require.NoError(t, env.store.CreateAgent(ctx, delAg))
	delConv := env.makeDMConversation(t, delAg, env.owner)
	_, sqlErr := env.sqlDB.ExecContext(ctx, `UPDATE agents SET deleted_at = ? WHERE id = ?`, time.Now().UTC(), delAg.ID)
	require.NoError(t, sqlErr)
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: delConv.ID, MessageID: uuid.NewString(),
		Body: "secret to deleted agent", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "agent", RecipientID: delAg.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "soft-deleted agent must emit 0 events")

	// 3d. Cross-project DM (agent in non-opted-in projB, synthetic in.ProjectID = projA) -> 0 events (SEC3-2.3).
	crossConv := env.makeDMConversation(t, env.agentPB, env.owner)
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: crossConv.ID, MessageID: uuid.NewString(),
		Body: "cross-project dm", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "agent", RecipientID: env.agentPB.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "cross-project DM must emit 0 events")

	// 3e. Bridge / non-native DM -> 0 events (SEC3-2.2).
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: dmConv.ID, MessageID: uuid.NewString(),
		Body: "bridged dm", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "agent", RecipientID: env.agentA.ID, IsBridgeSender: true,
	})
	assert.Equal(t, 0, countDMEvents(), "bridge sender DM must emit 0 events")

	slackKey, err := messages.DMConversationKey("agent", env.agentA.ID, "user", env.owner.ID)
	require.NoError(t, err)
	slackConv := &store.Conversation{
		ID: uuid.NewString(), Kind: "direct", Surface: "slack", ExternalRef: slackKey, DriftState: "active",
	}
	require.NoError(t, env.store.CreateConversation(ctx, slackConv))
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: slackConv.ID, MessageID: uuid.NewString(),
		Body: "slack dm", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "agent", RecipientID: env.agentA.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "non-native surface DM must emit 0 events")

	// 3f. Agent->user DM reply -> 0 events (R-P3-7 / SEC3-2.2).
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: dmConv.ID, MessageID: uuid.NewString(),
		Body: "agent reply", SenderKind: "agent", SenderID: env.agentA.ID,
		RecipientKind: "user", RecipientID: env.owner.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "R-P3-7: agent->user DM reply must never emit")

	// 3g. Human->human DM -> 0 events (SEC3-2.2).
	h2hKey, err := messages.DMConversationKey("user", env.owner.ID, "user", env.member.ID)
	require.NoError(t, err)
	h2hConv := &store.Conversation{
		ID: uuid.NewString(), Kind: "direct", Surface: "native", ExternalRef: h2hKey, DriftState: "active",
	}
	require.NoError(t, env.store.CreateConversation(ctx, h2hConv))
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: h2hConv.ID, MessageID: uuid.NewString(),
		Body: "h2h dm", SenderKind: "user", SenderID: env.owner.ID,
		RecipientKind: "user", RecipientID: env.member.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "human-to-human DM must emit 0 events")

	// 3h. Agent->agent DM -> 0 events (SEC3-2.2).
	a2aKey, err := messages.DMConversationKey("agent", env.agentA.ID, "agent", env.agentB.ID)
	require.NoError(t, err)
	a2aConv := &store.Conversation{
		ID: uuid.NewString(), Kind: "direct", Surface: "native", ExternalRef: a2aKey, DriftState: "active",
	}
	require.NoError(t, env.store.CreateConversation(ctx, a2aConv))
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: a2aConv.ID, MessageID: uuid.NewString(),
		Body: "a2a dm", SenderKind: "agent", SenderID: env.agentA.ID,
		RecipientKind: "agent", RecipientID: env.agentB.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "agent-to-agent DM must emit 0 events")

	// 3i. Delegate->agent DM -> 0 events under the existing user-only rule:
	// the DM branch requires SenderKind=="user" and RecipientKind=="agent",
	// and the DM-key parse requires a canonical agent+user pair.
	delegateID := uuid.NewString()
	delegateConv := &store.Conversation{
		ID: uuid.NewString(), Kind: "direct", Surface: "native",
		ExternalRef: "dm:agent:" + env.agentA.ID + ":delegate:" + delegateID, DriftState: "active",
	}
	require.NoError(t, env.store.CreateConversation(ctx, delegateConv))
	require.NoError(t, env.store.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: delegateConv.ID,
		PrincipalKind: "delegate", PrincipalID: delegateID, Role: "member", JoinedAt: time.Now().UTC(),
	}))
	require.NoError(t, env.store.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: delegateConv.ID,
		PrincipalKind: "agent", PrincipalID: env.agentA.ID, Role: "member", JoinedAt: time.Now().UTC(),
	}))
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: delegateConv.ID, MessageID: uuid.NewString(),
		Body: "delegate dm", SenderKind: "delegate", SenderID: delegateID,
		RecipientKind: "agent", RecipientID: env.agentA.ID,
	})
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: env.projA.ID, ConversationID: dmConv.ID, MessageID: uuid.NewString(),
		Body: "delegate sender on user-agent dm", SenderKind: "delegate", SenderID: delegateID,
		RecipientKind: "agent", RecipientID: env.agentA.ID,
	})
	assert.Equal(t, 0, countDMEvents(), "delegate sender DM must emit 0 events under the user-only rule")
}

// TestChatTriggerDirect_PerAgentRateLimiter_CheckBeforeConsume verifies R-P3-4 / SEC3-5.1:
//   - Per-agent burst 30 across multiple users DMing one agent;
//   - Check-before-consume: when agent bucket denies, conv bucket is NOT decremented;
//     when project bucket denies, neither conv nor agent bucket is decremented;
//   - Group events pass agentID == "" and never touch agentBuckets;
//   - Flooding agent A does not block agent B.
func TestChatTriggerDirect_PerAgentRateLimiter_CheckBeforeConsume(t *testing.T) {
	var lim chatTriggerRateLimiter
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)

	// 5 distinct users each send 6 DMs to agentA = 30 total (exact PerAgentChatDirectBurst).
	for u := 0; u < 5; u++ {
		convID := "conv-u" + string(rune('0'+u)) + "-agA"
		for m := 0; m < 6; m++ {
			ok, scope := lim.allow(convID, "agA", "proj1", now)
			require.True(t, ok, "message %d for user %d must be allowed (scope=%s)", m, u, scope)
		}
	}

	// 31st DM to agA from a fresh user conversation must be denied at "agent" scope
	// WITHOUT inserting or consuming convBuckets["conv-fresh-agA"].
	ok, scope := lim.allow("conv-fresh-agA", "agA", "proj1", now)
	assert.False(t, ok)
	assert.Equal(t, "agent", scope)
	assert.Nil(t, lim.convBuckets["conv-fresh-agA"], "denied agent check must not insert or consume conv bucket")

	// Existing user conv bucket also must not be decremented when agent bucket denies.
	beforeTokens := lim.convBuckets["conv-u0-agA"].tokens
	ok, scope = lim.allow("conv-u0-agA", "agA", "proj1", now)
	assert.False(t, ok)
	assert.Equal(t, "agent", scope)
	assert.Equal(t, beforeTokens, lim.convBuckets["conv-u0-agA"].tokens, "conv bucket must not lose tokens when agent bucket denies")

	// Flooding agA does NOT block agB in the same project.
	ok, scope = lim.allow("conv-u0-agB", "agB", "proj1", now)
	assert.True(t, ok, "agB must not be blocked by agA's per-agent cap (scope=%s)", scope)

	// Group events pass agentID == "" and never create or touch agentBuckets.
	agentCountBefore := len(lim.agentBuckets)
	ok, scope = lim.allow("conv-group-1", "", "proj1", now)
	assert.True(t, ok, "group event must be allowed (scope=%s)", scope)
	assert.Equal(t, agentCountBefore, len(lim.agentBuckets), "group event must not touch agentBuckets")

	// Drain project bucket (300 burst) via distinct group convs, then verify a direct DM
	// denied at "project" scope does NOT consume agB's per-agent bucket!
	var lim2 chatTriggerRateLimiter
	// Pre-seed agB with 1 allowed call so its bucket exists with 29.0 tokens.
	ok, _ = lim2.allow("conv-agB", "agB", "proj2", now)
	require.True(t, ok)
	// Drain remaining 299 project tokens across 5 group conversations (60 each = 299).
	drained := 0
	for g := 0; g < 6 && drained < trigger.PerProjectVerifiedBurst-1; g++ {
		gConv := "grp-" + string(rune('a'+g))
		for m := 0; m < trigger.PerEndpointBurst && drained < trigger.PerProjectVerifiedBurst-1; m++ {
			ok, _ = lim2.allow(gConv, "", "proj2", now)
			require.True(t, ok)
			drained++
		}
	}
	agBTokensBefore := lim2.agentBuckets["agB"].tokens
	convBTokensBefore := lim2.convBuckets["conv-agB"].tokens
	ok, scope = lim2.allow("conv-agB", "agB", "proj2", now)
	assert.False(t, ok)
	assert.Equal(t, "project", scope)
	assert.Equal(t, agBTokensBefore, lim2.agentBuckets["agB"].tokens, "project denial must NOT consume per-agent bucket")
	assert.Equal(t, convBTokensBefore, lim2.convBuckets["conv-agB"].tokens, "project denial must NOT consume per-conv bucket")
}

// TestChatTriggerDirect_FireTimeRefusals_And_BasisCrossWiring verifies:
//   - Q4 / SEC3-6.1: authorizeChatEventSource direct branch refusals + group branch unchanged;
//   - Q5 / SEC3-6.2 / SEC3-6.3: reactAction.Authorize refusals (opt-out, exp off, suspended user,
//     MessageModeNone, basis/kind cross-wiring, non-dm: externalRef).
func TestChatTriggerDirect_FireTimeRefusals_And_BasisCrossWiring(t *testing.T) {
	ctx := context.Background()
	env := newDirectTriggerTestEnv(t)

	require.NoError(t, env.store.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID: env.projA.ID, GroupEnabled: false, DirectEnabled: true, UpdatedBy: env.owner.ID,
	}))
	dmConv := env.makeDMConversation(t, env.agentA, env.owner)
	unboundGroup := env.makeGroupConversation(t, env.projA.ID, "unbound-q4", []*store.Agent{env.agentA}, []*store.User{env.owner}, false)

	// authorizeChatEventSource: direct allowed when opted in, unbound group still refused.
	dmEv := &store.TriggerEvent{ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: dmConv.ID}
	ok, err := authorizeChatEventSource(ctx, env.srv, dmEv)
	require.NoError(t, err)
	assert.True(t, ok)

	grpEv := &store.TriggerEvent{ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: unboundGroup.ID}
	ok, err = authorizeChatEventSource(ctx, env.srv, grpEv)
	require.NoError(t, err)
	assert.False(t, ok, "unbound group must remain refused by authorizeChatEventSource")

	// Experiment off -> authorizeChatEventSource refuses DM.
	setDirectTriggerExperiments(t, env.srv, true, true, false, true)
	ok, err = authorizeChatEventSource(ctx, env.srv, dmEv)
	require.NoError(t, err)
	assert.False(t, ok, "authorizeChatEventSource must refuse DM when hub.chat_triggers_direct is off")
	setDirectTriggerExperiments(t, env.srv, true, true, true, true)

	// Build a persisted DM message and react action for Authorize checks.
	storeMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: env.projA.ID, ConversationID: dmConv.ID,
		Sender: "user:" + env.owner.Email, SenderID: env.owner.ID,
		Recipient: "agent:" + env.agentA.Slug, RecipientID: env.agentA.ID,
		Msg: "hello dm", Type: "chat", CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, env.store.CreateMessage(ctx, storeMsg))

	react := &reactAction{srv: env.srv}
	ownerIdent := NewAuthenticatedUser(env.owner.ID, env.owner.Email, env.owner.DisplayName, env.owner.Role, "session")
	auth := FireAuthority{
		PrincipalKind:  store.DelegationPrincipalUser,
		PrincipalID:    env.owner.ID,
		CredentialKind: "session",
		Ceiling:        store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		ProjectID:      env.projA.ID,
		user:           env.owner,
	}

	makeFireReq := func(convID, basis string, agentIDs []string) hubfire.FireRequest {
		factsJSON, mErr := json.Marshal(map[string]any{
			"message": map[string]any{
				"id":        storeMsg.ID,
				"kind":      "text",
				"type":      "chat",
				"body":      "hello dm",
				"addressee": map[string]any{"basis": basis, "agent_ids": agentIDs},
				"context":   map[string]any{"conversation": map[string]any{"id": convID}},
			},
		})
		require.NoError(t, mErr)
		return hubfire.FireRequest{
			ProjectID: env.projA.ID,
			Payload:   `{"emoji":"👍","emojiName":"+1"}`,
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  env.projA.ID,
				SourceKind: store.TriggerSourceKindChat,
				SourceID:   convID,
				Type:       "chat.message.text",
				Origin:     "user",
				Attributes: map[string]string{
					"addressee_basis": basis,
					"addressee_count": "1",
				},
				FactsJSON: factsJSON,
			},
		}
	}

	// Basis/kind cross-wiring: direct conv with mention basis -> refused no_addressee (SEC3-6.1 / 3-6C).
	_, refusal, err := react.Authorize(ctx, makeFireReq(dmConv.ID, rulefacts.AddresseeBasisMention, []string{env.agentA.ID}), auth, ownerIdent)
	require.NoError(t, err)
	require.NotNil(t, refusal)
	assert.Equal(t, reactRefusalNoAddressee, refusal.Reason)

	// Direct conv with non-peer agentB -> refused no_addressee.
	_, refusal, err = react.Authorize(ctx, makeFireReq(dmConv.ID, rulefacts.AddresseeBasisDMPeer, []string{env.agentB.ID}), auth, ownerIdent)
	require.NoError(t, err)
	require.NotNil(t, refusal)
	assert.Equal(t, reactRefusalNoAddressee, refusal.Reason)

	// Group conv with dm_peer basis -> refused no_addressee.
	boundGroup := env.makeGroupConversation(t, env.projA.ID, "bound-cross", []*store.Agent{env.agentA}, []*store.User{env.owner}, true)
	_, refusal, err = react.Authorize(ctx, makeFireReq(boundGroup.ID, rulefacts.AddresseeBasisDMPeer, []string{env.agentA.ID}), auth, ownerIdent)
	require.NoError(t, err)
	require.NotNil(t, refusal)
	assert.Equal(t, reactRefusalNoAddressee, refusal.Reason)

	// Agent switched to MessageModeNone between emit and fire -> refused not_authorized (SEC3-6.2).
	env.agentA.MessageMode = store.MessageModeNone
	require.NoError(t, env.store.UpdateAgent(ctx, env.agentA))
	_, refusal, err = react.Authorize(ctx, makeFireReq(dmConv.ID, rulefacts.AddresseeBasisDMPeer, []string{env.agentA.ID}), auth, ownerIdent)
	require.NoError(t, err)
	require.NotNil(t, refusal)
	assert.Equal(t, reactRefusalNotAuthorized, refusal.Reason)
	env.agentA.MessageMode = store.MessageModeProject
	require.NoError(t, env.store.UpdateAgent(ctx, env.agentA))

	// DM user suspended between emit and fire -> refused not_authorized via authorizeAgentDMPeer (SEC3-6.2).
	dmUser := &store.User{
		ID: uuid.NewString(), Email: "suspended-dm@example.com", DisplayName: "Suspended",
		Role: store.UserRoleMember, Status: store.UserStatusSuspended, Created: time.Now().UTC(),
	}
	require.NoError(t, env.store.CreateUser(ctx, dmUser))
	suspConv := env.makeDMConversation(t, env.agentA, dmUser)
	suspMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: env.projA.ID, ConversationID: suspConv.ID,
		Sender: "user:" + dmUser.Email, SenderID: dmUser.ID,
		Recipient: "agent:" + env.agentA.Slug, RecipientID: env.agentA.ID,
		Msg: "hi", Type: "chat", CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, env.store.CreateMessage(ctx, suspMsg))
	suspFacts, _ := json.Marshal(map[string]any{
		"message": map[string]any{
			"id": suspMsg.ID, "kind": "text", "type": "chat", "body": "hi",
			"addressee": map[string]any{"basis": rulefacts.AddresseeBasisDMPeer, "agent_ids": []string{env.agentA.ID}},
			"context":   map[string]any{"conversation": map[string]any{"id": suspConv.ID}},
		},
	})
	_, refusal, err = react.Authorize(ctx, hubfire.FireRequest{
		ProjectID: env.projA.ID, Payload: `{"emoji":"👍","emojiName":"+1"}`,
		Event: &hubfire.FireEvent{
			ID: uuid.NewString(), ProjectID: env.projA.ID, SourceKind: store.TriggerSourceKindChat,
			SourceID: suspConv.ID, Type: "chat.message.text", Origin: "user",
			Attributes: map[string]string{"addressee_basis": "dm_peer", "addressee_count": "1"},
			FactsJSON:  suspFacts,
		},
	}, auth, ownerIdent)
	require.NoError(t, err)
	require.NotNil(t, refusal)
	assert.Equal(t, reactRefusalNotAuthorized, refusal.Reason)

	// Disable direct between emit and fire -> both authorizeChatEventSource and reactAction.Authorize refuse (SEC3-7.1).
	require.NoError(t, env.store.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID: env.projA.ID, GroupEnabled: false, DirectEnabled: false, UpdatedBy: env.owner.ID,
	}))
	_, _, _, err = env.store.DeleteChatTriggerDirectDataForProject(ctx, env.projA.ID)
	require.NoError(t, err)
	ok, err = authorizeChatEventSource(ctx, env.srv, dmEv)
	require.NoError(t, err)
	assert.False(t, ok)
	_, refusal, err = react.Authorize(ctx, makeFireReq(dmConv.ID, rulefacts.AddresseeBasisDMPeer, []string{env.agentA.ID}), auth, ownerIdent)
	require.NoError(t, err)
	require.NotNil(t, refusal)
	assert.Equal(t, reactRefusalUnsupportedSource, refusal.Reason)

	// Group flag off -> reactAction.Authorize refuses group conversation with reactRefusalUnsupportedSource.
	_, refusal, err = react.Authorize(ctx, makeFireReq(unboundGroup.ID, rulefacts.AddresseeBasisMention, []string{env.agentA.ID}), auth, ownerIdent)
	require.NoError(t, err)
	require.NotNil(t, refusal)
	assert.Equal(t, reactRefusalUnsupportedSource, refusal.Reason)
}
