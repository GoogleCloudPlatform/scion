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

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func doChatOracleAgentReq(t *testing.T, srv *Server, agent *store.Agent, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	ident := &agentIdentityWrapper{
		AgentTokenClaims: &AgentTokenClaims{
			ProjectID: agent.ProjectID,
			Scopes: []AgentTokenScope{
				ScopeAgentStatusUpdate,
				ScopeAgentNotify,
				ScopeProjectRead,
			},
		},
	}
	ident.Subject = agent.ID
	ctx := contextWithIdentity(req.Context(), ident)
	ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(ident))
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)
	return rr
}

func countProjectChatBindings(t *testing.T, s store.Store, projectID string) int {
	t.Helper()
	bindings, err := s.ListChatTriggerBindings(context.Background(), projectID)
	require.NoError(t, err)
	return len(bindings)
}

// TestChatContentRouter_Oracle_A_NoBindingRefusedForHumanAndAgent is Oracle (a)
// for ptone/scion#10797 (994-rescope §6.5): creating a chat trigger for an
// unbound conversation NEVER binds implicitly for ANY principal (human or agent).
// Zero binding rows are written, and the refusal shape/status matches what
// POST .../trigger-sources/chat/bindings (`scion trigger chat bind`) returns
// for that principal (plus the bind hint when a human could bind it).
func TestChatContentRouter_Oracle_A_NoBindingRefusedForHumanAndAgent(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s, projA, projB, owner, _, outsider := newChatTriggerOracleServer(t)

	// Group conversation in projA where owner is an active participant (unbound).
	groupConv := &store.Conversation{
		ID:          uuid.NewString(),
		ProjectID:   &projA.ID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":ops-room",
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, groupConv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: groupConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		Role:           "member",
		JoinedAt:       now,
	}))

	// Direct (1:1) conversation in projA where owner is an active participant.
	dmConv := &store.Conversation{
		ID:          uuid.NewString(),
		ProjectID:   &projA.ID,
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:user:" + owner.ID + ":user:" + uuid.NewString(),
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, dmConv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: dmConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		Role:           "member",
		JoinedAt:       now,
	}))

	// Group conversation in projB where owner is an active participant.
	projBConv := &store.Conversation{
		ID:          uuid.NewString(),
		ProjectID:   &projB.ID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projB.ID + ":other-project-room",
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, projBConv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: projBConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		Role:           "member",
		JoinedAt:       now,
	}))

	// Target agent in projA (created by owner; can create triggers to self).
	agent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "watcher",
		Name:      "Watcher",
		ProjectID: projA.ID,
		Phase:     "running",
		CreatedBy: owner.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	bindPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat/bindings"
	triggersPath := "/api/v1/projects/" + projA.ID + "/triggers"

	makeTriggerBody := func(name, convID string) map[string]any {
		return map[string]any{
			"name":   name,
			"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": convID},
			"match": map[string]any{
				"types": []string{"chat.message.text"},
				"rules": []map[string]any{
					{"dialect": "cel", "expr": `event.message.body.matches("deploy")`},
				},
			},
			"subject": map[string]any{
				"expr": "event.subject",
				"mode": "reuse",
			},
			"action": map[string]any{
				"type":    store.TriggerActionMessage,
				"agentId": agent.ID,
				"message": "route match",
			},
		}
	}

	require.Equal(t, 0, countProjectChatBindings(t, s, projA.ID))

	// 1. Agent principal: bind refusal == create refusal (403 forbidden, same body), zero bindings written.
	agentBindRR := doChatOracleAgentReq(t, srv, agent, http.MethodPost, bindPath, map[string]any{
		"conversationId": groupConv.ID,
	})
	require.Equal(t, http.StatusForbidden, agentBindRR.Code)

	agentCreateRR := doChatOracleAgentReq(t, srv, agent, http.MethodPost, triggersPath, makeTriggerBody("agent-unbound", groupConv.ID))
	assert.Equal(t, agentBindRR.Code, agentCreateRR.Code, "agent create on unbound conversation must match bind HTTP status; body=%s", agentCreateRR.Body.String())
	assert.JSONEq(t, agentBindRR.Body.String(), agentCreateRR.Body.String(), "agent create on unbound conversation must match bind refusal body")
	assert.Equal(t, 0, countProjectChatBindings(t, s, projA.ID), "zero binding rows written after agent refusal")

	// 2. Human non-participant (outsider with admin role): bind refusal == create refusal (404 not_found, no existence oracle), zero bindings written.
	outsiderBindRR := doChatTriggerOracleReq(t, srv, outsider, http.MethodPost, bindPath, map[string]any{
		"conversationId": groupConv.ID,
	})
	require.Equal(t, http.StatusNotFound, outsiderBindRR.Code)

	outsiderCreateRR := doChatTriggerOracleReq(t, srv, outsider, http.MethodPost, triggersPath, makeTriggerBody("outsider-unbound", groupConv.ID))
	assert.Equal(t, outsiderBindRR.Code, outsiderCreateRR.Code, "non-participant human create must match bind HTTP status; body=%s", outsiderCreateRR.Body.String())
	assert.JSONEq(t, outsiderBindRR.Body.String(), outsiderCreateRR.Body.String(), "non-participant human create must match bind refusal body")
	assert.Equal(t, 0, countProjectChatBindings(t, s, projA.ID), "zero binding rows written after non-participant refusal")

	// 3. Human participant on direct (1:1) conversation: bind refusal == create refusal (409 conversation_not_bindable), zero bindings written.
	dmBindRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPath, map[string]any{
		"conversationId": dmConv.ID,
	})
	require.Equal(t, http.StatusConflict, dmBindRR.Code)

	dmCreateRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, triggersPath, makeTriggerBody("dm-unbound", dmConv.ID))
	assert.Equal(t, dmBindRR.Code, dmCreateRR.Code, "direct conversation create must match bind HTTP status; body=%s", dmCreateRR.Body.String())
	assert.JSONEq(t, dmBindRR.Body.String(), dmCreateRR.Body.String(), "direct conversation create must match bind refusal body")
	assert.Equal(t, 0, countProjectChatBindings(t, s, projA.ID), "zero binding rows written after direct refusal")

	// 4. Human participant on cross-project conversation: bind refusal == create refusal (400 conversation_project_mismatch), zero bindings written.
	crossBindRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPath, map[string]any{
		"conversationId": projBConv.ID,
	})
	require.Equal(t, http.StatusBadRequest, crossBindRR.Code)

	crossCreateRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, triggersPath, makeTriggerBody("cross-unbound", projBConv.ID))
	assert.Equal(t, crossBindRR.Code, crossCreateRR.Code, "cross-project conversation create must match bind HTTP status; body=%s", crossCreateRR.Body.String())
	assert.JSONEq(t, crossBindRR.Body.String(), crossCreateRR.Body.String(), "cross-project conversation create must match bind refusal body")
	assert.Equal(t, 0, countProjectChatBindings(t, s, projA.ID), "zero binding rows written after cross-project refusal")

	// 5. Human participant on bindable-but-unbound group conversation: NEVER binds implicitly;
	// refused with 400 and prints the bind hint (`scion trigger chat bind <convID>`).
	humanCreateRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, triggersPath, makeTriggerBody("human-unbound", groupConv.ID))
	assert.Equal(t, http.StatusBadRequest, humanCreateRR.Code, "human create on unbound group conversation must be refused; body=%s", humanCreateRR.Body.String())
	assert.Contains(t, humanCreateRR.Body.String(), "scion trigger chat bind "+groupConv.ID, "refusal must include bind hint")
	assert.Equal(t, 0, countProjectChatBindings(t, s, projA.ID), "zero binding rows written after human unbound refusal")
}

// TestChatContentRouter_Oracle_B_ExistingBindingFiresEndToEnd is Oracle (b) for
// ptone/scion#10797: with an existing binding, a chat content-router trigger
// created for the conversation fires end-to-end on a matching group post and
// skips a non-matching post.
func TestChatContentRouter_Oracle_B_ExistingBindingFiresEndToEnd(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)

	topicID := "topic:" + uuid.NewString()
	groupConv := &store.Conversation{
		ID:          uuid.NewString(),
		ProjectID:   &projA.ID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":" + topicID,
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, groupConv))
	require.NoError(t, srv.webChatStore.CreateTopic(ctx, WebChatTopic{
		ID:             topicID,
		ProjectID:      projA.ID,
		Name:           "releases",
		ConversationID: groupConv.ID,
		CreatedBy:      owner.ID,
		CreatedAt:      now,
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: groupConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		Role:           "member",
		JoinedAt:       now,
	}))

	// Bind conversation explicitly first.
	bindPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat/bindings"
	bindRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPath, map[string]any{
		"conversationId": groupConv.ID,
	})
	require.Equal(t, http.StatusCreated, bindRR.Code, "bind must succeed; body=%s", bindRR.Body.String())

	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(recDisp)

	targetAgent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "release-bot",
		Name:      "Release Bot",
		ProjectID: projA.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	// Compile the chat.content_router preset via the neutral compile route.
	compileRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "chat.content_router",
		"fields": map[string]any{
			"pattern":         `(?i)deploy\s+prod`,
			"conversation_id": groupConv.ID,
		},
	})
	require.Equal(t, http.StatusOK, compileRR.Code, "compile preset must succeed; body=%s", compileRR.Body.String())

	var compiled struct {
		Match struct {
			Types []string `json:"types"`
			Rules []struct {
				Dialect string `json:"dialect"`
				Expr    string `json:"expr"`
			} `json:"rules"`
		} `json:"match"`
		Subject struct {
			Expr string `json:"expr"`
			Mode string `json:"mode"`
		} `json:"subject"`
		Form map[string]any `json:"form"`
	}
	require.NoError(t, json.Unmarshal(compileRR.Body.Bytes(), &compiled))
	require.NotEmpty(t, compiled.Match.Rules)

	// Author the trigger via HTTP (bound conversation).
	createRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/projects/"+projA.ID+"/triggers", map[string]any{
		"name":   "prod-deploy-router",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": groupConv.ID},
		"match": map[string]any{
			"types": compiled.Match.Types,
			"rules": compiled.Match.Rules,
			"form":  compiled.Form,
		},
		"subject": map[string]any{
			"expr": compiled.Subject.Expr,
			"mode": compiled.Subject.Mode,
		},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": targetAgent.ID,
			"message": "Matched chat message in ${event.subject}",
			"offline": "queue",
		},
	})
	require.Equal(t, http.StatusCreated, createRR.Code, "create chat trigger must succeed; body=%s", createRR.Body.String())
	var createdTr TriggerResponse
	require.NoError(t, json.Unmarshal(createRR.Body.Bytes(), &createdTr))

	// Post a matching group message.
	sendPath := "/api/v1/chat/conversations/" + topicID + "/messages"
	sendRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, sendPath, map[string]any{
		"content": "Please deploy prod now",
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, sendRR.Code, "group send must succeed; body=%s", sendRR.Body.String())

	evs, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evs.Items, 1)

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)

	evPayload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: evs.Items[0].ID,
	})
	require.NoError(t, err)
	res := disp.HandleItem(ctx, durablequeue.Item{
		Seq:       1,
		Kind:      trigger.EventQueueKind,
		DedupKey:  evs.Items[0].ID,
		ProjectID: projA.ID,
		Payload:   evPayload,
	}, nil)
	require.True(t, res.Done, "HandleItem must succeed; err=%v", res.Err)

	fires, err := s.ListTriggerFires(ctx, store.TriggerFireFilter{
		ProjectID: projA.ID,
		TriggerID: createdTr.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	assert.Equal(t, store.TriggerFireStatusFired, fires.Items[0].Status)

	// Post a non-matching group message and verify the trigger does not fire again.
	nonMatchRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, sendPath, map[string]any{
		"content": "Just checking in on staging",
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, nonMatchRR.Code, "non-matching group send must succeed; body=%s", nonMatchRR.Body.String())

	evsAfter, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evsAfter.Items, 2)

	var nonMatchEventID string
	for _, ev := range evsAfter.Items {
		if ev.ID != evs.Items[0].ID {
			nonMatchEventID = ev.ID
			break
		}
	}
	require.NotEmpty(t, nonMatchEventID, "expected distinct trigger event for non-matching post")

	nonMatchPayload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: nonMatchEventID,
	})
	require.NoError(t, err)
	nonMatchRes := disp.HandleItem(ctx, durablequeue.Item{
		Seq:       2,
		Kind:      trigger.EventQueueKind,
		DedupKey:  nonMatchEventID,
		ProjectID: projA.ID,
		Payload:   nonMatchPayload,
	}, nil)
	require.True(t, nonMatchRes.Done, "HandleItem for non-matching post must succeed; err=%v", nonMatchRes.Err)

	firesAfter, err := s.ListTriggerFires(ctx, store.TriggerFireFilter{
		ProjectID: projA.ID,
		TriggerID: createdTr.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, firesAfter.Items, 1, "non-matching group post must not produce a new trigger fire")
}

// TestChatContentRouter_Oracle_C_PresetRegistrationAndV3Compile is Oracle (c)
// for ptone/scion#10797: chat.content_router registers through the neutral
// TriggerSourcePresetProvider (Catalog + pure Compile, ResolveFields == nil)
// and compiles to a clean env v3 CEL rule over event.message.*.
func TestChatContentRouter_Oracle_C_PresetRegistrationAndV3Compile(t *testing.T) {
	reg, ok := LookupTriggerSourceHub(store.TriggerSourceKindChat)
	require.True(t, ok)
	require.NotNil(t, reg.Presets, "chat source registration must provide Presets")
	assert.NotNil(t, reg.Presets.Catalog, "chat preset provider must supply Catalog")
	assert.NotNil(t, reg.Presets.Compile, "chat preset provider must supply pure Compile")
	assert.Nil(t, reg.Presets.ResolveFields, "chat preset provider must keep ResolveFields nil (pure compile)")

	srv, _, _, _, owner, _, _ := newChatTriggerOracleServer(t)

	// 1. Listed via GET /api/v1/trigger-presets?source=chat
	listRR := doChatTriggerOracleReq(t, srv, owner, http.MethodGet, "/api/v1/trigger-presets?source=chat", nil)
	require.Equal(t, http.StatusOK, listRR.Code, "body=%s", listRR.Body.String())
	var presets []map[string]any
	require.NoError(t, json.Unmarshal(listRR.Body.Bytes(), &presets))
	require.Len(t, presets, 2)
	assert.Equal(t, "chat.content_router", presets[0]["id"])
	assert.Equal(t, "chat", presets[0]["source"])
	assert.Equal(t, "chat.auto_react", presets[1]["id"])
	assert.Equal(t, "chat", presets[1]["source"])

	// 2. Compiled output is a clean env v3 CEL rule with zero LintMatch warnings.
	compileRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "chat.content_router",
		"fields": map[string]any{
			"pattern": `(?i)incident|sev1`,
		},
	})
	require.Equal(t, http.StatusOK, compileRR.Code, "body=%s", compileRR.Body.String())

	var compiled struct {
		Match struct {
			Types []string `json:"types"`
			Rules []struct {
				Dialect string `json:"dialect"`
				Expr    string `json:"expr"`
			} `json:"rules"`
		} `json:"match"`
		Subject struct {
			Expr string `json:"expr"`
			Mode string `json:"mode"`
		} `json:"subject"`
		SuggestedAction *struct {
			Type string `json:"type"`
		} `json:"suggested_action"`
	}
	require.NoError(t, json.Unmarshal(compileRR.Body.Bytes(), &compiled))
	require.Equal(t, []string{"chat.message.text"}, compiled.Match.Types)
	require.Len(t, compiled.Match.Rules, 1)
	assert.Equal(t, ruleengine.DialectCEL, compiled.Match.Rules[0].Dialect)
	assert.Contains(t, compiled.Match.Rules[0].Expr, "event.message.body.matches(")
	assert.NotContains(t, compiled.Match.Rules[0].Expr, "event.payload", "preset must use typed v3 event.message.*, never map-root event.payload")
	assert.Equal(t, "event.subject", compiled.Subject.Expr)
	assert.Equal(t, "reuse", compiled.Subject.Mode)
	require.NotNil(t, compiled.SuggestedAction)
	assert.Equal(t, store.TriggerActionMessage, compiled.SuggestedAction.Type)

	// Compile & lint under env v3.
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	rule := triggerrule.Rule{Dialect: compiled.Match.Rules[0].Dialect, Expr: compiled.Match.Rules[0].Expr}
	require.NoError(t, rules.CompileMatch(context.Background(), rule))
	warns, err := rules.LintMatch(context.Background(), rule)
	require.NoError(t, err)
	assert.Empty(t, warns, "compiled preset rule must produce zero v3 advisory lint warnings")
	require.NoError(t, rules.CompileSubject(context.Background(), triggerrule.Rule{
		Dialect: ruleengine.DialectCEL,
		Expr:    compiled.Subject.Expr,
	}))

	// 3. Non-printable / control rune in pattern -> HTTP 400 naming field "pattern", zero triggers created.
	badCompileRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "chat.content_router",
		"fields": map[string]any{
			"pattern": "deploy\x01prod",
		},
	})
	require.Equal(t, http.StatusBadRequest, badCompileRR.Code, "control rune in pattern must return 400; body=%s", badCompileRR.Body.String())
	assert.Contains(t, badCompileRR.Body.String(), `"field":"pattern"`)
	assert.Contains(t, badCompileRR.Body.String(), `"code":"invalid_characters"`)
}

// TestChatContentRouter_Oracle_D_ListTriggersSourceChat is Oracle (d) for
// ptone/scion#10797: listing triggers filtered by --source chat returns ONLY
// chat triggers.
func TestChatContentRouter_Oracle_D_ListTriggersSourceChat(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)

	// Create one webhook trigger and one chat trigger in projA.
	actionPayload := `{"agentId":"` + uuid.NewString() + `","message":"ping"}`
	require.NoError(t, s.CreateTrigger(ctx, &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projA.ID,
		Name:          "wh-trigger",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      uuid.NewString(),
		Status:        store.TriggerStatusActive,
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: actionPayload,
		CreatedBy:     owner.ID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}))
	chatTrID := uuid.NewString()
	require.NoError(t, s.CreateTrigger(ctx, &store.Trigger{
		ID:            chatTrID,
		ProjectID:     projA.ID,
		Name:          "chat-router-trigger",
		SourceKind:    store.TriggerSourceKindChat,
		SourceID:      uuid.NewString(),
		Status:        store.TriggerStatusActive,
		MatchTypes:    []string{"chat.message.text"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: actionPayload,
		CreatedBy:     owner.ID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}))

	rr := doChatTriggerOracleReq(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projA.ID+"/triggers?source=chat", nil)
	require.Equal(t, http.StatusOK, rr.Code, "body=%s", rr.Body.String())

	var resp ListTriggersResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.Len(t, resp.Triggers, 1)
	assert.Equal(t, chatTrID, resp.Triggers[0].ID)
	assert.Equal(t, store.TriggerSourceKindChat, resp.Triggers[0].Source.Kind)
}
