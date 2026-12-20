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
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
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
	require.NoError(t, e.store.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{ProjectID: e.project.ID, GroupEnabled: true, UpdatedBy: e.owner.ID}))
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

type r42AllowAllAuth struct{}

func (*r42AllowAllAuth) AuthorizeEventSource(context.Context, *store.TriggerEvent) (bool, error) {
	return true, nil
}

// TestChatTriggerR4_2_BrokerInbound_EmitsOnceWhenBound is the R4-2 oracle for
// POST /api/v1/broker/inbound (handleBrokerInbound):
//   - Bound external group conversation + flag on -> emits exactly 1 chat.message.text event
//     with conversation.surface from the conversation row, origin == "bridge" (arch-go-v1 pin (c)),
//     event.target populated with the single named agent (arch-go-v1), and matches default
//     triggers (IncludeAgentMessages == false).
//   - Unbound external group conversation -> emits 0 events.
//   - Flag hub.chat_triggers off -> emits 0 events.
//   - Direct DM (Phase 5, Surface set, no ExternalRef) -> emits 0 events.
//   - Broadcast -> emits 0 events.
//   - Request-supplied bridge markers on a native conversation do NOT produce origin == "bridge".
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

	// 4. Bound external group conversation + flag ON -> emits exactly 1 event with origin == "bridge" and event.target set.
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
	assert.Equal(t, "bridge", ev.Origin, "hub-verified non-native broker-inbound must derive origin=bridge (arch-go-v1 pin (c))")
	assert.Equal(t, "bridge", ev.Attributes["origin"])
	assert.LessOrEqual(t, len(ev.Facts), store.MaxTriggerEventFactsBytes)

	snap, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(ev.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	msgObj := snap["message"]
	bodyVal, ok := msgObj.ObjectField("body")
	require.True(t, ok)
	assert.Equal(t, "deploy from slack", bodyVal)
	originVal, ok := msgObj.ObjectField("origin")
	require.True(t, ok)
	assert.Equal(t, "bridge", originVal)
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

	// arch-go-v1: single-recipient broker-inbound populates event.target with the named agent.
	targetObj, hasTarget := snap["target"]
	require.True(t, hasTarget, "single-recipient broker-inbound must populate event.target")
	targetID, ok := targetObj.ObjectField("id")
	require.True(t, ok)
	assert.Equal(t, env.agent1.ID, targetID)
	targetKind, ok := targetObj.ObjectField("kind")
	require.True(t, ok)
	assert.Equal(t, "agent", targetKind)

	// arch-go-v1 pin (c): bridge origin matches by default (IncludeAgentMessages: false).
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	tr := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            env.project.ID,
		Name:                 "bridge-default-match",
		SourceKind:           store.TriggerSourceKindChat,
		SourceID:             boundConv.ID,
		MatchTypes:           []string{"chat.message.text"},
		MatchRules:           []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.message.origin == "bridge" && event.target.id == "` + env.agent1.ID + `"`}},
		ActionType:           store.TriggerActionMessage,
		ActionPayload:        `{"agentId":"` + env.agent1.ID + `","message":"matched"}`,
		IncludeAgentMessages: false,
		Status:               store.TriggerStatusActive,
	}
	evalRes, err := trigger.Evaluate(context.Background(), trigger.EvalInput{
		Event:       trigger.FireEventFromStored(&ev, nil),
		StoredEvent: &ev,
		Triggers:    []*store.Trigger{tr},
		Mode:        trigger.EvalDryRun,
	}, trigger.EvalDeps{
		Rules:            rules,
		Experiment:       func(string) bool { return true },
		SourceAuthorizer: &r42AllowAllAuth{},
	})
	require.NoError(t, err)
	require.Len(t, evalRes.Candidates, 1)
	assert.Equal(t, trigger.CandidateOutcomeMatched, evalRes.Candidates[0].Outcome,
		"bridge origin must match by default without include_agent_messages")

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

	// 6. Pin (c): request-supplied bridge markers on a non-broker/native emit do NOT set origin=bridge.
	nativeConv := env.createBoundExternalGroup(t, "native", "NATIVE:1001")
	env.srv.emitChatTriggerEvent(context.Background(), chatTriggerEmitInput{
		ProjectID:      env.project.ID,
		ConversationID: nativeConv.ID,
		MessageID:      uuid.NewString(),
		Body:           "is_bridge:true origin:bridge",
		SenderKind:     "user",
		SenderID:       env.owner.ID,
		SenderSlug:     env.owner.Email,
		SenderName:     env.owner.DisplayName,
		IsBridgeSender: false, // non-broker caller never sets IsBridgeSender
	})
	evs = env.listChatEvents(t)
	require.Len(t, evs, 2)
	var nativeEv *store.TriggerEvent
	for i := range evs {
		if evs[i].SourceID == nativeConv.ID {
			nativeEv = &evs[i]
			break
		}
	}
	require.NotNil(t, nativeEv)
	assert.Equal(t, "user", nativeEv.Origin, "non-broker/native emit must stay origin=user, never bridge")

	// 6b. rev10049 O1: IsBridgeSender=true on a native conversation surface MUST
	// still derive origin="user" (pins convSurface != "native" guard at chat_trigger_emit.go:428).
	nativeBridgeMsgID := uuid.NewString()
	env.srv.emitChatTriggerEvent(context.Background(), chatTriggerEmitInput{
		ProjectID:      env.project.ID,
		ConversationID: nativeConv.ID,
		MessageID:      nativeBridgeMsgID,
		Body:           "bridge flag on native surface",
		SenderKind:     "user",
		SenderID:       env.owner.ID,
		SenderSlug:     env.owner.Email,
		SenderName:     env.owner.DisplayName,
		IsBridgeSender: true,
	})
	evs = env.listChatEvents(t)
	require.Len(t, evs, 3)
	var nativeBridgeEv *store.TriggerEvent
	for i := range evs {
		if evs[i].DedupKey == nativeBridgeMsgID {
			nativeBridgeEv = &evs[i]
			break
		}
	}
	require.NotNil(t, nativeBridgeEv)
	assert.Equal(t, "user", nativeBridgeEv.Origin, "IsBridgeSender=true on native surface must stay origin=user, never bridge")
	assert.Equal(t, "user", nativeBridgeEv.Attributes["origin"])
}

// TestChatTriggerR4_2_BrokerInboundRouted_EmitsOnceNoDoubleEmit is the R4-2
// oracle for POST /api/v1/broker/inbound/routed (dispatchRoutedRecipient):
//   - Bound external group with @alpha @beta (primary + mention secondary in
//     the same conversation) emits EXACTLY 1 event (no double emission),
//     origin == "bridge", event.target ABSENT (multi-recipient).
//   - Bound external group routed to ONE named agent (@alpha) emits 1 event
//     with event.target POPULATED (arch-go-v1).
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

	// 4. Bound external group + flag ON + primary + secondary mention -> EXACTLY 1 event, target ABSENT.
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
	assert.Equal(t, "bridge", ev.Origin)

	snap, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(ev.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	_, hasTarget := snap["target"]
	assert.False(t, hasTarget, "multi-recipient routed group post must omit event.target")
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

	// 5. Single-recipient routed broker-inbound (@alpha only) -> emits 1 event with event.target POPULATED.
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
			Msg:       "@alpha single routed",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	evs = env.listChatEvents(t)
	require.Len(t, evs, 2)
	var singleEv *store.TriggerEvent
	for i := range evs {
		if evs[i].ID != ev.ID {
			singleEv = &evs[i]
			break
		}
	}
	require.NotNil(t, singleEv)
	singleSnap, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(singleEv.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	singleTarget, hasSingleTarget := singleSnap["target"]
	require.True(t, hasSingleTarget, "single-recipient routed broker-inbound must populate event.target")
	singleTargetID, ok := singleTarget.ObjectField("id")
	require.True(t, ok)
	assert.Equal(t, env.agent1.ID, singleTargetID)
}

// TestChatTriggerR4_2_MentionCopy_EmitsStandaloneAndNoDoubleEmit is the R4-2
// oracle for mention copy units (copy = true):
//   - Standalone copy unit (copyIntent=true, copyFanoutCopy=false) landing in a
//     bound group conversation emits exactly 1 event with delivery.copy == true,
//     origin == "agent", event.target == agent2 (arch-go-v1).
//   - Delegated agent copy stays origin == "agent" (arch-go-v1 pin (d)).
//   - Dedup pins (arch-go-v1 pin (b)):
//   - primary in group A + copy in group B => 2 events;
//   - duplicate copy in group A (FanoutCopy=true or ErrAlreadyExists) => 1 event, 0 audits.
//   - Non-copy direct agent DM (copyIntent=false) emits 0 events.
func TestChatTriggerR4_2_MentionCopy_EmitsStandaloneAndNoDoubleEmit(t *testing.T) {
	ctx := context.Background()
	env := newR42OracleEnv(t)
	projID := env.project.ID

	groupA := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projID + ":copy-ops-a",
		ProjectID:   &projID,
		DriftState:  "active",
	}
	groupB := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projID + ":copy-ops-b",
		ProjectID:   &projID,
		DriftState:  "active",
	}
	for _, g := range []*store.Conversation{groupA, groupB} {
		require.NoError(t, env.store.CreateConversation(ctx, g))
		require.NoError(t, env.store.AddParticipant(ctx, &store.ConversationParticipant{
			ID:             uuid.NewString(),
			ConversationID: g.ID,
			PrincipalKind:  "agent",
			PrincipalID:    env.agent1.ID,
			Role:           "member",
			JoinedAt:       time.Now().UTC(),
		}))
		env.bindGroupConversation(t, g.ID)
	}

	senderIdent := artifactTestAgent(env.agent1.ID, projID, ScopeAgentNotify)
	convResultA := &messaging.ConversationResult{
		ConversationID: groupA.ID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    groupA.ExternalRef,
	}
	convResultB := &messaging.ConversationResult{
		ConversationID: groupB.ID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    groupB.ExternalRef,
	}

	// 1. Standalone copy unit (copyIntent=true, copyFanoutCopy=false) in group A -> emits 1 event with delivery.copy=true & target=agent2.
	_, dmErr := env.srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    env.agent1,
		SenderIdentity: senderIdent,
		TargetAgent:    env.agent2,
		Msg:            "@beta please verify staging",
		Type:           messages.TypeMention,
		Metadata: map[string]string{
			"mention_source":   groupA.ExternalRef,
			"mention_position": "body",
		},
		ConversationID: groupA.ID,
		ConvResult:     convResultA,
		ProjectID:      projID,
		SkipPhaseGate:  true,
		copyIntent:     true,
		copyFanoutCopy: false,
	})
	require.Nil(t, dmErr, "standalone mention copy ExecuteAgentDM must succeed")

	evs := env.listChatEvents(t)
	require.Len(t, evs, 1, "standalone mention copy in bound group must emit exactly 1 event")
	ev := evs[0]
	assert.Equal(t, groupA.ID, ev.SourceID)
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
	targetObj, hasTarget := snap["target"]
	require.True(t, hasTarget, "ExecuteAgentDM mention copy must populate event.target")
	targetID, ok := targetObj.ObjectField("id")
	require.True(t, ok)
	assert.Equal(t, env.agent2.ID, targetID)

	// 2. Duplicate copy in group A (FanoutCopy=true + ErrAlreadyExists backstop) -> 1 event, 0 audits (arch-go-v1 pin (b)).
	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(origLogger)

	_, dmErr = env.srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:         env.agent1,
		SenderIdentity:      senderIdent,
		TargetAgent:         env.agent2,
		Msg:                 "@beta fanout duplicate guard",
		Type:                messages.TypeMention,
		Metadata:            map[string]string{"mention_source": groupA.ExternalRef, "mention_position": "body"},
		ConversationID:      groupA.ID,
		ConvResult:          convResultA,
		ProjectID:           projID,
		SkipPhaseGate:       true,
		copyIntent:          true,
		copyFanoutCopy:      true,
		copyParentMessageID: ev.DedupKey,
	})
	require.Nil(t, dmErr)
	// Also exercise direct ErrAlreadyExists on the same (chat, groupA, ev.DedupKey) tuple.
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projID,
		ConversationID:  groupA.ID,
		MessageID:       uuid.NewString(),
		DedupKey:        ev.DedupKey,
		Body:            "duplicate dedup key",
		SenderKind:      "agent",
		SenderID:        env.agent1.ID,
		SenderAgent:     env.agent1,
		RecipientKind:   "agent",
		RecipientID:     env.agent2.ID,
		RecipientAgent:  env.agent2,
		DeliverySurface: "mention_delivery",
		DeliveryVia:     "body-mention",
		Copy:            true,
	})
	assert.Len(t, env.listChatEvents(t), 1, "duplicate copy in group A must NOT double-emit")
	assert.NotContains(t, logBuf.String(), "trigger.chat.facts_unavailable", "ErrAlreadyExists must be a silent return with 0 audits")
	assert.NotContains(t, logBuf.String(), "trigger.chat.persist_failed", "ErrAlreadyExists must not log persist_failed")

	// Also pin that FanoutCopy=true skips BEFORE any store read (even with a fresh MessageID and empty DedupKey).
	var fanoutSourceLookups atomic.Int64
	fanoutHS := &hubstorefakes.HookStore{
		Store: env.store,
		OnGetChatTriggerProjectSource: func(ctx context.Context, projectID string) (*store.ChatTriggerProjectSource, error) {
			fanoutSourceLookups.Add(1)
			return env.store.GetChatTriggerProjectSource(ctx, projectID)
		},
		OnGetConversation: func(ctx context.Context, id string) (*store.Conversation, error) {
			fanoutSourceLookups.Add(1)
			return env.store.GetConversation(ctx, id)
		},
	}
	fanoutProbe := &Server{store: fanoutHS, experiments: env.srv.experiments}
	fanoutProbe.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      projID,
		ConversationID: groupA.ID,
		MessageID:      uuid.NewString(),
		Body:           "fanout copy must not read store",
		SenderKind:     "agent",
		SenderID:       env.agent1.ID,
		FanoutCopy:     true,
		Copy:           true,
	})
	assert.Equal(t, int64(0), fanoutSourceLookups.Load(), "FanoutCopy=true must skip before any store read")

	// 3. Pin (b): primary in group A + standalone copy in group B => 2 events total.
	_, dmErr = env.srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    env.agent1,
		SenderIdentity: senderIdent,
		TargetAgent:    env.agent2,
		Msg:            "@beta standalone copy in group B",
		Type:           messages.TypeMention,
		Metadata:       map[string]string{"mention_source": groupB.ExternalRef, "mention_position": "body"},
		ConversationID: groupB.ID,
		ConvResult:     convResultB,
		ProjectID:      projID,
		SkipPhaseGate:  true,
		copyIntent:     true,
		copyFanoutCopy: false,
	})
	require.Nil(t, dmErr)
	assert.Len(t, env.listChatEvents(t), 2, "primary in group A + standalone copy in group B must emit 2 events")

	// 4. Pin (d): Delegated agent copy stays OriginAgent (Delegated affects self-delivery only, never origin).
	env.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projID,
		ConversationID:  groupB.ID,
		MessageID:       uuid.NewString(),
		Body:            "delegated agent copy",
		SenderKind:      "agent",
		SenderID:        env.agent1.ID,
		SenderAgent:     env.agent1,
		RecipientKind:   "agent",
		RecipientID:     env.agent1.ID, // same agent, but Delegated=true so NOT self-delivery
		RecipientAgent:  env.agent1,
		Delegated:       true,
		DeliverySurface: "mention_delivery",
		DeliveryVia:     "body-mention",
		Copy:            true,
	})
	evs = env.listChatEvents(t)
	require.Len(t, evs, 3)
	var delEv *store.TriggerEvent
	for i := range evs {
		if strings.Contains(evs[i].Payload, "delegated agent copy") {
			delEv = &evs[i]
			break
		}
	}
	require.NotNil(t, delEv)
	assert.Equal(t, "agent", delEv.Origin, "delegated agent copy must remain origin=agent (arch-go-v1 pin (d))")

	// 5. Direct DM (copyIntent=false, direct conversation) -> 0 additional events.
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
	assert.Len(t, env.listChatEvents(t), 3, "direct agent DM must emit 0 events")
}

// TestChatTriggerR4_2_ScheduledSelfDelivery_Filtered is the R4-2 oracle for
// scheduled self-delivery filtering per #9950 and arch-go-v1 pin (a):
//   - Scheduled self-callback (recorded principal == target agent, non-delegated)
//     is classified SelfDelivery=true by scheduledMessageSelfDelivery and emits
//     0 chat trigger events with zero binding/conversation lookups.
//   - Pre-computed SelfDelivery=true skips before any store lookup even if a
//     bound group ConversationID is supplied.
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

	// 2. Drive deliverMessageAction for a scheduled self-delivery -> 0 chat trigger events.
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

	// 3. Verify emitChatTriggerEvent skips self-delivery BEFORE any store lookup (both via
	// pre-computed SelfDelivery=true and via principal comparison).
	var bindingLookups atomic.Int64
	hs := &hubstorefakes.HookStore{
		Store: env.store,
		OnGetChatTriggerProjectSource: func(ctx context.Context, projectID string) (*store.ChatTriggerProjectSource, error) {
			bindingLookups.Add(1)
			return env.store.GetChatTriggerProjectSource(ctx, projectID)
		},
		OnGetConversation: func(ctx context.Context, id string) (*store.Conversation, error) {
			bindingLookups.Add(1)
			return env.store.GetConversation(ctx, id)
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
	probeSrv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      env.project.ID,
		ConversationID: uuid.NewString(),
		MessageID:      uuid.NewString(),
		Body:           "precomputed self delivery must not read store",
		SenderKind:     "agent",
		SenderID:       env.agent1.ID,
		SelfDelivery:   true,
	})
	assert.Equal(t, int64(0), bindingLookups.Load(), "self-delivery must skip before any store read")
}

// TestChatTriggerR4_2_ScheduledEmitPassesDelegated pins ptone/scion#11120 item 2:
// if scheduled messages ever gain a conversation and start emitting via
// deliverMessageAction -> emitChatTriggerEvent, both SelfDelivery and Delegated
// MUST be passed through on chatTriggerEmitInput so #9950 self-delivery filtering
// (and Delivery.Delegated) stay accurate.
func TestChatTriggerR4_2_ScheduledEmitPassesDelegated(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "action_message.go", nil, 0)
	require.NoError(t, err)

	var foundDeliverEmit bool
	var foundAuthorizeDelegated bool

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		switch fn.Name.Name {
		case "deliverMessageAction":
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "emitChatTriggerEvent" {
					return true
				}
				foundDeliverEmit = true
				require.Len(t, call.Args, 2, "emitChatTriggerEvent takes (ctx, chatTriggerEmitInput)")
				lit, ok := call.Args[1].(*ast.CompositeLit)
				require.True(t, ok, "emitChatTriggerEvent arg 2 must be a chatTriggerEmitInput composite literal")
				keys := map[string]bool{}
				for _, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if id, ok := kv.Key.(*ast.Ident); ok {
							keys[id.Name] = true
						}
					}
				}
				assert.True(t, keys["SelfDelivery"], "deliverMessageAction emitChatTriggerEvent must pass SelfDelivery")
				assert.True(t, keys["Delegated"], "deliverMessageAction emitChatTriggerEvent must pass Delegated (ptone/scion#11120)")
				return true
			})
		case "Authorize":
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				id, ok := lit.Type.(*ast.Ident)
				if !ok || id.Name != "messageAuthorized" {
					return true
				}
				for _, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Delegated" {
							foundAuthorizeDelegated = true
						}
					}
				}
				return true
			})
		}
	}

	require.True(t, foundDeliverEmit, "expected deliverMessageAction to call emitChatTriggerEvent")
	require.True(t, foundAuthorizeDelegated, "expected messageAction.Authorize to populate messageAuthorized.Delegated")
}

// TestChatTriggerR4_2_AgentWithBridgeSender_OriginMatchesHubAudit verifies the
// ptone/scion#11120 arch checkpoint parity invariant: when an agent sender is
// emitted with IsBridgeSender=true on a non-native conversation surface, the
// serialized facts.message.origin derived by rulefacts.deriveOrigin MUST equal
// the hub origin classification at chat_trigger_emit.go ("agent", never "bridge").
func TestChatTriggerR4_2_AgentWithBridgeSender_OriginMatchesHubAudit(t *testing.T) {
	env := newR42OracleEnv(t)
	slackConv := env.createBoundExternalGroup(t, "slack", "C0PARITY:1001")

	msgID := uuid.NewString()
	env.srv.emitChatTriggerEvent(context.Background(), chatTriggerEmitInput{
		ProjectID:      env.project.ID,
		ConversationID: slackConv.ID,
		MessageID:      msgID,
		Body:           "agent message on slack with bridge marker",
		SenderKind:     "agent",
		SenderID:       env.agent1.ID,
		SenderSlug:     env.agent1.Slug,
		SenderAgent:    env.agent1,
		IsBridgeSender: true,
	})

	evs := env.listChatEvents(t)
	require.Len(t, evs, 1)
	ev := evs[0]
	assert.Equal(t, msgID, ev.DedupKey)
	assert.Equal(t, "agent", ev.Origin, "hub origin classification must be agent for agent+IsBridgeSender")
	assert.Equal(t, "agent", ev.Attributes["origin"])

	var factsMap struct {
		Message struct {
			Origin string `json:"origin"`
		} `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(ev.Facts), &factsMap))
	assert.Equal(t, ev.Origin, factsMap.Message.Origin,
		"emitted facts.message.origin must match hub origin classification (agent, not bridge)")
}

// TestChatTriggerR4_2_EmissionGoldens pins A2/A3-shaped emission goldens per
// R4-2 delivery path (showing origin, event.target presence/absence per
// arch-go-v1, conversation.surface, delivery.copy, and projected-only facts [D1]).
func TestChatTriggerR4_2_EmissionGoldens(t *testing.T) {
	ctx := context.Background()
	env := newR42OracleEnv(t)
	now := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC).Format(time.RFC3339)
	updateGoldens := os.Getenv("UPDATE_GOLDENS") == "1"

	normalize := func(ev store.TriggerEvent, convID string) map[string]any {
		var factsMap map[string]any
		require.NoError(t, json.Unmarshal([]byte(ev.Facts), &factsMap))
		// Normalize dynamic UUIDs and timestamps deterministically while preserving full shape.
		raw, err := json.MarshalIndent(map[string]any{
			"source_kind": ev.SourceKind,
			"type":        ev.Type,
			"origin":      ev.Origin,
			"attributes":  ev.Attributes,
			"facts":       factsMap,
		}, "", "  ")
		require.NoError(t, err)
		s := string(raw)
		repls := [][2]string{
			{ev.DedupKey, "<MSG_ID>"},
			{convID, "<CONV_ID>"},
			{env.project.ID, "<PROJECT_ID>"},
			{env.owner.ID, "<USER_ID>"},
			{env.agent1.ID, "<AGENT1_ID>"},
			{env.agent2.ID, "<AGENT2_ID>"},
		}
		for _, r := range repls {
			if r[0] != "" {
				s = strings.ReplaceAll(s, r[0], r[1])
			}
		}
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(s), &out))
		if f, ok := out["facts"].(map[string]any); ok {
			if m, ok := f["message"].(map[string]any); ok {
				if _, has := m["created_at"]; has {
					m["created_at"] = "<CREATED_AT>"
				}
			}
		}
		return out
	}

	assertGolden := func(t *testing.T, name string, got map[string]any) {
		t.Helper()
		gotBytes, err := json.MarshalIndent(got, "", "  ")
		require.NoError(t, err)
		gotBytes = append(gotBytes, '\n')
		goldenPath := filepath.Join("testdata", name+".golden.json")
		if updateGoldens {
			require.NoError(t, os.WriteFile(goldenPath, gotBytes, 0o644))
			return
		}
		wantBytes, err := os.ReadFile(goldenPath)
		require.NoError(t, err, "missing golden %s (run with UPDATE_GOLDENS=1 to generate)", goldenPath)
		assert.Equal(t, string(wantBytes), string(gotBytes), "golden mismatch for %s", name)
	}

	// 1. Broker-inbound single-recipient (slack): origin=bridge, target=AGENT1_ID.
	slackConv := env.createBoundExternalGroup(t, "slack", "G_SLACK:1")
	topic := "scion.project." + env.project.ID + ".agent." + env.agent1.Slug + ".messages"
	rec := env.postBroker(t, "/api/v1/broker/inbound", "slack", inboundMessageRequest{
		Topic:       topic,
		Surface:     "slack",
		ExternalRef: "G_SLACK:1",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "slack",
			Sender:    "user:" + env.owner.Email,
			Recipient: "agent:" + env.agent1.Slug,
			Msg:       "golden slack inbound",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	evs := env.listChatEvents(t)
	require.Len(t, evs, 1)
	assertGolden(t, "chat_trigger_r4_2_broker_inbound", normalize(evs[0], slackConv.ID))

	// 2. Routed broker-inbound multi-recipient (discord @alpha @beta): origin=bridge, target ABSENT.
	discordConv := env.createBoundExternalGroup(t, "discord", "G_DISCORD:1")
	rec = env.postBroker(t, "/api/v1/broker/inbound/routed", "discord", routedInboundRequest{
		ProjectID:    env.project.ID,
		DefaultAgent: env.agent1.Slug,
		Surface:      "discord",
		ExternalRef:  "G_DISCORD:1",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "discord",
			Sender:    "user:" + env.owner.Email,
			Msg:       "@alpha @beta golden discord multi",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	evs = env.listChatEvents(t)
	require.Len(t, evs, 2)
	var multiEv store.TriggerEvent
	for _, e := range evs {
		if e.SourceID == discordConv.ID {
			multiEv = e
		}
	}
	assertGolden(t, "chat_trigger_r4_2_broker_inbound_routed_multi", normalize(multiEv, discordConv.ID))

	// 3. Routed broker-inbound single-recipient (discord @alpha): origin=bridge, target=AGENT1_ID.
	discordSingleConv := env.createBoundExternalGroup(t, "discord", "G_DISCORD:2")
	rec = env.postBroker(t, "/api/v1/broker/inbound/routed", "discord", routedInboundRequest{
		ProjectID:    env.project.ID,
		DefaultAgent: env.agent1.Slug,
		Surface:      "discord",
		ExternalRef:  "G_DISCORD:2",
		Message: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: now,
			Channel:   "discord",
			Sender:    "user:" + env.owner.Email,
			Msg:       "@alpha golden discord single",
			Type:      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	evs = env.listChatEvents(t)
	require.Len(t, evs, 3)
	var singleEv store.TriggerEvent
	for _, e := range evs {
		if e.SourceID == discordSingleConv.ID {
			singleEv = e
		}
	}
	assertGolden(t, "chat_trigger_r4_2_broker_inbound_routed_single", normalize(singleEv, discordSingleConv.ID))

	// 4. Standalone ExecuteAgentDM mention copy: origin=agent, delivery.copy=true, target=AGENT2_ID.
	projID := env.project.ID
	copyConv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projID + ":golden-copy",
		ProjectID:   &projID,
		DriftState:  "active",
	}
	require.NoError(t, env.store.CreateConversation(ctx, copyConv))
	require.NoError(t, env.store.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: copyConv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    env.agent1.ID,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))
	env.bindGroupConversation(t, copyConv.ID)
	senderIdent := artifactTestAgent(env.agent1.ID, projID, ScopeAgentNotify)
	_, dmErr := env.srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    env.agent1,
		SenderIdentity: senderIdent,
		TargetAgent:    env.agent2,
		Msg:            "@beta golden mention copy",
		Type:           messages.TypeMention,
		Metadata:       map[string]string{"mention_source": copyConv.ExternalRef, "mention_position": "body"},
		ConversationID: copyConv.ID,
		ConvResult:     &messaging.ConversationResult{ConversationID: copyConv.ID, Kind: "group", Surface: "native", ExternalRef: copyConv.ExternalRef},
		ProjectID:      projID,
		SkipPhaseGate:  true,
		copyIntent:     true,
		copyFanoutCopy: false,
	})
	require.Nil(t, dmErr)
	evs = env.listChatEvents(t)
	require.Len(t, evs, 4)
	var copyEv store.TriggerEvent
	for _, e := range evs {
		if e.SourceID == copyConv.ID {
			copyEv = e
		}
	}
	assertGolden(t, "chat_trigger_r4_2_mention_copy", normalize(copyEv, copyConv.ID))
}
