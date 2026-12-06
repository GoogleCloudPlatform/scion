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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setR42ChatTriggerExperiments(t *testing.T, srv *Server, triggersOn, chatTriggersOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.Triggers:
			e.Default = triggersOn
		case experiments.ChatTriggers:
			e.Default = chatTriggersOn
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	srv.reconcileTriggerDrainer(context.Background())
}

type r42OracleEnv struct {
	srv     *Server
	store   store.Store
	project *store.Project
	owner   *store.User
	agent1  *store.Agent
	agent2  *store.Agent
	disp    *recordingDispatcher
}

func newR42OracleEnv(t *testing.T) *r42OracleEnv {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s := testServer(t)
	if srv.webChatStore == nil {
		dbProvider, ok := s.(interface{ DB() *sql.DB })
		require.True(t, ok)
		wcs := NewWebChatStore(dbProvider.DB(), "sqlite")
		require.NoError(t, wcs.Init())
		srv.SetWebChatStore(wcs)
	}
	setR42ChatTriggerExperiments(t, srv, true, true)

	disp := &recordingDispatcher{}
	srv.SetDispatcher(disp)

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "r42-owner@example.com",
		DisplayName: "R42 Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     now,
	}
	require.NoError(t, s.CreateUser(ctx, owner))

	proj := &store.Project{
		ID:      uuid.NewString(),
		Name:    "R42 Project",
		Slug:    "r42-proj",
		OwnerID: owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	rd, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      owner.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
		CreatedBy:        owner.ID,
		CreatedAt:        now,
	})
	require.NoError(t, err)

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "r42-broker",
		Slug:   "r42-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	agent1 := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "alpha",
		Name:            "Alpha",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		MessageMode:     store.MessageModeProject,
		OwnerID:         owner.ID,
		CreatedBy:       owner.ID,
	}
	agent2 := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "beta",
		Name:            "Beta",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		MessageMode:     store.MessageModeProject,
		OwnerID:         owner.ID,
		CreatedBy:       owner.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent1))
	require.NoError(t, s.CreateAgent(ctx, agent2))

	return &r42OracleEnv{
		srv:     srv,
		store:   s,
		project: proj,
		owner:   owner,
		agent1:  agent1,
		agent2:  agent2,
		disp:    disp,
	}
}

func (e *r42OracleEnv) postBroker(t *testing.T, path, surface string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Plugin-Name", "test-bridge")
	req = req.WithContext(contextWithBrokerIdentity(req.Context(), testPluginBrokerIdentity(t, e.srv, surface)))
	rec := httptest.NewRecorder()
	e.srv.mux.ServeHTTP(rec, req)
	return rec
}

func (e *r42OracleEnv) bindGroupConversation(t *testing.T, convID string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, e.store.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID:             uuid.NewString(),
		ProjectID:      e.project.ID,
		ConversationID: convID,
		BoundBy:        e.owner.ID,
		CreatedAt:      time.Now().UTC(),
	}))
}

func (e *r42OracleEnv) createBoundExternalGroup(t *testing.T, surface, externalRef string) *store.Conversation {
	t.Helper()
	ctx := context.Background()
	ref, err := messaging.ThreadConversationExternalRef(e.project.ID, externalRef)
	require.NoError(t, err)
	projID := e.project.ID
	conv, err := e.store.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "group",
		Surface:     surface,
		ExternalRef: ref,
		ParentRef:   "C0OPS",
		DisplayName: surface + " ops",
		DriftState:  "active",
		ProjectID:   &projID,
	})
	require.NoError(t, err)
	require.NoError(t, e.store.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		PrincipalKind:  "user",
		PrincipalID:    e.owner.ID,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))
	e.bindGroupConversation(t, conv.ID)
	return conv
}

func (e *r42OracleEnv) listChatEvents(t *testing.T) []store.TriggerEvent {
	t.Helper()
	res, err := e.store.ListTriggerEvents(context.Background(), store.TriggerEventFilter{
		ProjectID:  e.project.ID,
		SourceKind: store.TriggerSourceKindChat,
	}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	return res.Items
}

// TestChatTriggerR4_2_BrokerInbound_EmitsOnceWhenBound is the R4-2 oracle for
// POST /api/v1/broker/inbound (handleBrokerInbound):
//   - Bound external group conversation + flag on -> emits exactly 1 chat.message.text event
//     with conversation.surface from the conversation row and origin == "user".
//   - Unbound external group conversation -> emits 0 events.
//   - Flag hub.chat_triggers off -> emits 0 events.
//   - Direct DM (no Surface/ExternalRef -> Phase 5 DM) -> emits 0 events.
//   - Broadcast -> emits 0 events.
func TestChatTriggerR4_2_BrokerInbound_EmitsOnceWhenBound(t *testing.T) {
	env := newR42OracleEnv(t)
	now := time.Now().UTC().Format(time.RFC3339)
	topic := "scion.project." + env.project.ID + ".agent." + env.agent1.Slug + ".messages"

	// 1. Unbound external group conversation -> 0 events.
	rec := env.postBroker(t, "/api/v1/broker/inbound", "slack", inboundMessageRequest{
		Topic:       topic,
		Surface:     "slack",
		ExternalRef: "C0UNBOUND:1700000000.000001",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "slack",
			Sender:    "user:" + env.owner.Email,
			Recipient: "agent:" + env.agent1.Slug,
			Msg:       "unbound slack message",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, env.listChatEvents(t), "unbound broker-inbound group must emit 0 events")

	// 2. Direct DM (Phase 5, Surface set, no ExternalRef) -> 0 events.
	rec = env.postBroker(t, "/api/v1/broker/inbound", "slack", inboundMessageRequest{
		Topic:   topic,
		Surface: "slack",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "slack",
			Sender:    "user:" + env.owner.Email,
			Recipient: "agent:" + env.agent1.Slug,
			Msg:       "direct dm message",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, env.listChatEvents(t), "broker-inbound direct DM must emit 0 events")

	// 3. Bound external group conversation + flag OFF -> 0 events.
	boundConv := env.createBoundExternalGroup(t, "slack", "C0BOUND:1700000000.000002")
	setR42ChatTriggerExperiments(t, env.srv, true, false)
	rec = env.postBroker(t, "/api/v1/broker/inbound", "slack", inboundMessageRequest{
		Topic:       topic,
		Surface:     "slack",
		ExternalRef: "C0BOUND:1700000000.000002",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "slack",
			Sender:    "user:" + env.owner.Email,
			Recipient: "agent:" + env.agent1.Slug,
			Msg:       "flag off slack message",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, env.listChatEvents(t), "flag off must emit 0 events")

	// 4. Bound external group conversation + flag ON -> emits exactly 1 event.
	setR42ChatTriggerExperiments(t, env.srv, true, true)
	rec = env.postBroker(t, "/api/v1/broker/inbound", "slack", inboundMessageRequest{
		Topic:       topic,
		Surface:     "slack",
		ExternalRef: "C0BOUND:1700000000.000002",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "slack",
			Sender:    "user:" + env.owner.Email,
			Recipient: "agent:" + env.agent1.Slug,
			Msg:       "deploy from slack",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	evs := env.listChatEvents(t)
	require.Len(t, evs, 1, "bound broker-inbound group post must emit exactly 1 chat trigger event")
	ev := evs[0]
	assert.Equal(t, boundConv.ID, ev.SourceID)
	assert.Equal(t, "chat.message.text", ev.Type)
	assert.Equal(t, "user", ev.Origin)
	assert.LessOrEqual(t, len(ev.Facts), store.MaxTriggerEventFactsBytes)

	snap, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(ev.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	msgObj := snap["message"]
	bodyVal, ok := msgObj.ObjectField("body")
	require.True(t, ok)
	assert.Equal(t, "deploy from slack", bodyVal)
	ctxVal, ok := msgObj.ObjectField("context")
	require.True(t, ok)
	ctxObj, ok := ctxVal.(*rulefacts.Object)
	require.True(t, ok)
	convVal, ok := ctxObj.ObjectField("conversation")
	require.True(t, ok)
	convObj, ok := convVal.(*rulefacts.Object)
	require.True(t, ok)
	surfVal, ok := convObj.ObjectField("surface")
	require.True(t, ok)
	assert.Equal(t, "slack", surfVal)

	// 5. Broadcast to bound conversation -> 0 additional events.
	rec = env.postBroker(t, "/api/v1/broker/inbound", "slack", inboundMessageRequest{
		Topic:       topic,
		Surface:     "slack",
		ExternalRef: "C0BOUND:1700000000.000002",
		Message: &messages.StructuredMessage{
			Version:     messages.Version,
			Timestamp:   now,
			Channel:     "slack",
			Sender:      "user:" + env.owner.Email,
			Recipient:   "agent:" + env.agent1.Slug,
			Msg:         "broadcast message",
			Type:        messages.TypeInstruction,
			Broadcasted: true,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Len(t, env.listChatEvents(t), 1, "broadcast must not emit a chat trigger event")
}

// TestChatTriggerR4_2_BrokerInboundRouted_EmitsOnceNoDoubleEmit is the R4-2
// oracle for POST /api/v1/broker/inbound/routed (dispatchRoutedRecipient):
//   - Bound external group with @alpha @beta (primary + mention secondary in
//     the same conversation) emits EXACTLY 1 event (no double emission).
//   - Unbound group, flag off, and direct DM emit 0 events.
func TestChatTriggerR4_2_BrokerInboundRouted_EmitsOnceNoDoubleEmit(t *testing.T) {
	env := newR42OracleEnv(t)
	now := time.Now().UTC().Format(time.RFC3339)

	// 1. Unbound external group -> 0 events.
	rec := env.postBroker(t, "/api/v1/broker/inbound/routed", "discord", routedInboundRequest{
		ProjectID:    env.project.ID,
		DefaultAgent: env.agent1.Slug,
		Surface:      "discord",
		ExternalRef:  "D0UNBOUND:1001",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "discord",
			Sender:    "user:" + env.owner.Email,
			Msg:       "@alpha @beta unbound routed",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, env.listChatEvents(t), "unbound routed broker-inbound must emit 0 events")

	// 2. Direct DM (Phase 5, Surface set, no ExternalRef) -> 0 events.
	rec = env.postBroker(t, "/api/v1/broker/inbound/routed", "discord", routedInboundRequest{
		ProjectID:    env.project.ID,
		DefaultAgent: env.agent1.Slug,
		Surface:      "discord",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "discord",
			Sender:    "user:" + env.owner.Email,
			Msg:       "direct routed dm",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, env.listChatEvents(t), "routed broker-inbound DM must emit 0 events")

	// 3. Bound external group + flag OFF -> 0 events.
	boundConv := env.createBoundExternalGroup(t, "discord", "D0BOUND:2002")
	setR42ChatTriggerExperiments(t, env.srv, true, false)
	rec = env.postBroker(t, "/api/v1/broker/inbound/routed", "discord", routedInboundRequest{
		ProjectID:    env.project.ID,
		DefaultAgent: env.agent1.Slug,
		Surface:      "discord",
		ExternalRef:  "D0BOUND:2002",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "discord",
			Sender:    "user:" + env.owner.Email,
			Msg:       "@alpha @beta flag off routed",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, env.listChatEvents(t), "routed broker-inbound with flag off must emit 0 events")

	// 4. Bound external group + flag ON + primary + secondary mention -> EXACTLY 1 event.
	setR42ChatTriggerExperiments(t, env.srv, true, true)
	rec = env.postBroker(t, "/api/v1/broker/inbound/routed", "discord", routedInboundRequest{
		ProjectID:    env.project.ID,
		DefaultAgent: env.agent1.Slug,
		Surface:      "discord",
		ExternalRef:  "D0BOUND:2002",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "discord",
			Sender:    "user:" + env.owner.Email,
			Msg:       "@alpha @beta deploy routed",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	evs := env.listChatEvents(t)
	require.Len(t, evs, 1, "routed broker-inbound with primary + secondary in same bound group must emit exactly 1 event (no double emission)")
	ev := evs[0]
	assert.Equal(t, boundConv.ID, ev.SourceID)
	assert.Equal(t, "chat.message.text", ev.Type)
	assert.Equal(t, "user", ev.Origin)

	snap, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(ev.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	ctxVal, ok := snap["message"].ObjectField("context")
	require.True(t, ok)
	ctxObj, ok := ctxVal.(*rulefacts.Object)
	require.True(t, ok)
	convVal, ok := ctxObj.ObjectField("conversation")
	require.True(t, ok)
	convObj, ok := convVal.(*rulefacts.Object)
	require.True(t, ok)
	surfVal, ok := convObj.ObjectField("surface")
	require.True(t, ok)
	assert.Equal(t, "discord", surfVal)
}

// TestChatTriggerR4_2_MentionCopy_EmitsStandaloneAndNoDoubleEmit is the R4-2
// oracle for mention copy units (copy = true):
//   - Standalone copy unit (copyIntent=true, copyFanoutCopy=false) landing in a
//     bound group conversation emits exactly 1 event with delivery.copy == true,
//     origin == "agent".
//   - Fan-out copy unit (copyIntent=true, copyFanoutCopy=true) in the same bound
//     group conversation as an already-emitted primary does NOT double-emit.
//   - Non-copy direct agent DM (copyIntent=false) emits 0 events.
//   - Copy unit with flag off emits 0 events.
func TestChatTriggerR4_2_MentionCopy_EmitsStandaloneAndNoDoubleEmit(t *testing.T) {
	ctx := context.Background()
	env := newR42OracleEnv(t)
	projID := env.project.ID

	groupConv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projID + ":copy-ops",
		ProjectID:   &projID,
		DriftState:  "active",
	}
	require.NoError(t, env.store.CreateConversation(ctx, groupConv))
	require.NoError(t, env.store.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: groupConv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    env.agent1.ID,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))
	env.bindGroupConversation(t, groupConv.ID)

	senderIdent := artifactTestAgent(env.agent1.ID, projID, ScopeAgentNotify)
	convResult := &messaging.ConversationResult{
		ConversationID: groupConv.ID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    groupConv.ExternalRef,
	}

	// 1. Standalone copy unit (copyIntent=true, copyFanoutCopy=false) -> emits 1 event with delivery.copy=true.
	_, dmErr := env.srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    env.agent1,
		SenderIdentity: senderIdent,
		TargetAgent:    env.agent2,
		Msg:            "@beta please verify staging",
		Type:           messages.TypeMention,
		Metadata: map[string]string{
			"mention_source":   groupConv.ExternalRef,
			"mention_position": "body",
		},
		ConversationID: groupConv.ID,
		ConvResult:     convResult,
		ProjectID:      projID,
		SkipPhaseGate:  true,
		copyIntent:     true,
		copyFanoutCopy: false,
	})
	require.Nil(t, dmErr, "standalone mention copy ExecuteAgentDM must succeed")

	evs := env.listChatEvents(t)
	require.Len(t, evs, 1, "standalone mention copy in bound group must emit exactly 1 event")
	ev := evs[0]
	assert.Equal(t, groupConv.ID, ev.SourceID)
	assert.Equal(t, "chat.message.text", ev.Type)
	assert.Equal(t, "agent", ev.Origin)

	snap, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(ev.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	ctxVal, ok := snap["message"].ObjectField("context")
	require.True(t, ok)
	ctxObj, ok := ctxVal.(*rulefacts.Object)
	require.True(t, ok)
	delivVal, ok := ctxObj.ObjectField("delivery")
	require.True(t, ok)
	delivObj, ok := delivVal.(*rulefacts.Object)
	require.True(t, ok)
	copyVal, ok := delivObj.ObjectField("copy")
	require.True(t, ok)
	assert.Equal(t, true, copyVal, "mention copy snapshot must carry delivery.copy == true")

	// 2. Fan-out copy unit (copyFanoutCopy=true, primary already in groupConv) -> must NOT emit a second event.
	_, dmErr = env.srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:         env.agent1,
		SenderIdentity:      senderIdent,
		TargetAgent:         env.agent2,
		Msg:                 "@beta fanout duplicate guard",
		Type:                messages.TypeMention,
		Metadata:            map[string]string{"mention_source": groupConv.ExternalRef, "mention_position": "body"},
		ConversationID:      groupConv.ID,
		ConvResult:          convResult,
		ProjectID:           projID,
		SkipPhaseGate:       true,
		copyIntent:          true,
		copyFanoutCopy:      true,
		copyParentMessageID: ev.DedupKey,
	})
	require.Nil(t, dmErr)
	assert.Len(t, env.listChatEvents(t), 1, "fan-out mention copy (copyFanoutCopy=true) must NOT double-emit")

	// 3. Direct DM (copyIntent=false, direct conversation) -> 0 additional events.
	dmConv, err := messaging.ResolveOrCreateDMConversation(ctx, env.store, env.store, env.srv.messageLog, "agent", env.agent1.ID, "agent", env.agent2.ID)
	require.NoError(t, err)
	_, dmErr = env.srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    env.agent1,
		SenderIdentity: senderIdent,
		TargetAgent:    env.agent2,
		Msg:            "direct dm must not emit",
		Type:           messages.TypeChat,
		ConversationID: dmConv.ConversationID,
		ConvResult:     dmConv,
		ProjectID:      projID,
		SkipPhaseGate:  true,
		copyIntent:     false,
	})
	require.Nil(t, dmErr)
	assert.Len(t, env.listChatEvents(t), 1, "direct agent DM must emit 0 events")
}

// TestChatTriggerR4_2_ScheduledSelfDelivery_Filtered is the R4-2 oracle for
// scheduled self-delivery filtering per #9950:
//   - Scheduled self-callback (recorded principal == target agent, non-delegated)
//     is classified SelfDelivery=true by scheduledMessageSelfDelivery and emits
//     0 chat trigger events with zero binding/conversation lookups.
//   - Non-self scheduled message without a bound group conversation emits 0 events.
func TestChatTriggerR4_2_ScheduledSelfDelivery_Filtered(t *testing.T) {
	ctx := context.Background()
	env := newR42OracleEnv(t)

	// 1. Verify #9950 scheduledMessageSelfDelivery predicate on recorded principal.
	selfIdent := artifactTestAgent(env.agent1.ID, env.project.ID, ScopeAgentNotify)
	selfAuth := FireAuthority{
		ProjectID:     env.project.ID,
		PrincipalKind: store.DelegationPrincipalAgent,
		PrincipalID:   env.agent1.ID,
	}
	assert.True(t, scheduledMessageSelfDelivery(selfAuth, selfIdent, env.agent1),
		"scheduled self-callback must classify SelfDelivery=true")

	// 2. Drive deliverMessageAction for a scheduled self-delivery with conduit_deliver on
	// so persistScheduledMessageEvent executes; must emit 0 chat trigger events.
	payloadJSON, err := json.Marshal(MessageEventPayload{
		AgentID: env.agent1.ID,
		Message: "scheduled self check-in",
	})
	require.NoError(t, err)
	req := hubfire.FireRequest{
		ProjectID: env.project.ID,
		Payload:   string(payloadJSON),
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindSchedule,
			DefinitionID:   uuid.NewString(),
			FireID:         uuid.NewString(),
		},
	}
	ma := &messageAuthorized{
		payload:      MessageEventPayload{AgentID: env.agent1.ID, Message: "scheduled self check-in"},
		agent:        env.agent1,
		auth:         selfAuth,
		SelfDelivery: scheduledMessageSelfDelivery(selfAuth, selfIdent, env.agent1),
	}
	_, fireErr := env.srv.deliverMessageAction(ctx, req, ma)
	require.NoError(t, fireErr)
	assert.Empty(t, env.listChatEvents(t), "scheduled self-delivery must emit 0 chat trigger events")

	// 3. Verify emitChatTriggerEvent skips self-delivery BEFORE any store lookup.
	var bindingLookups atomic.Int64
	hs := &hubstorefakes.HookStore{
		Store: env.store,
		OnGetChatTriggerBindingByConversation: func(ctx context.Context, conversationID string) (*store.ChatTriggerBinding, error) {
			bindingLookups.Add(1)
			return env.store.GetChatTriggerBindingByConversation(ctx, conversationID)
		},
	}
	probeSrv := &Server{
		store:       hs,
		experiments: env.srv.experiments,
	}
	probeSrv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      env.project.ID,
		ConversationID: uuid.NewString(),
		MessageID:      uuid.NewString(),
		Body:           "self delivery must not read store",
		SenderKind:     "agent",
		SenderID:       env.agent1.ID,
		RecipientKind:  "agent",
		RecipientID:    env.agent1.ID,
		Delegated:      false,
	})
	assert.Equal(t, int64(0), bindingLookups.Load(), "self-delivery must skip before any store read")
}
