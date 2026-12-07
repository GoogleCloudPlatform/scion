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
	"strings"
	"sync"
	"testing"
	"time"

	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// h1CaptureSlogRecords swaps slog.Default for a JSON handler during fn and
// returns parsed log records whose message or "event" equals targetEvent.
func h1CaptureSlogRecords(t *testing.T, targetEvent string, fn func()) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	fn()

	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec["msg"] == targetEvent || rec["event"] == targetEvent {
			out = append(out, rec)
		}
	}
	return out
}

// TestH1Oracle_AuthoringValidation pins Scope 1 + §6.11(1b):
//   - history: {messages: N <= 50 | since: duration <= 24h} accepted on chat + message
//   - out-of-range or empty history rejected with 400
//   - non-chat source rejected with 400
//   - dispatch_agent (create_agent) rejected with 400 code history_unsupported_for_action
func TestH1Oracle_AuthoringValidation(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC()

	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-auth-target",
		Name:            "H1 Auth Target",
		ProjectID:       projA.ID,
		Phase:           "running",
		Activity:        "idle",
		RuntimeBrokerID: "broker-h1",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":h1-auth-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
		CreatedAt:   now,
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		JoinedAt:       now,
	}))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		BoundBy:        owner.ID,
		CreatedAt:      now,
	}))

	// Create a webhook endpoint to test non-chat rejection.
	ep := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projA.ID,
		Name:                "h1-webhook",
		OwnerPrincipalKind:  "user",
		OwnerPrincipalID:    owner.ID,
		OwnerCredentialKind: "session",
		AuthMode:            store.WebhookAuthModeHMAC,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		MaxBodyBytes:        65536,
		RatePerSecond:       10,
		RateBurst:           20,
		ReplayWindowSeconds: 300,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	require.NoError(t, s.CreateWebhookEndpoint(ctx, ep))

	createPath := "/api/v1/projects/" + projA.ID + "/triggers"

	t.Run("valid messages window on chat message action accepted", func(t *testing.T) {
		resp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, createPath, map[string]any{
			"name":   "h1-valid-messages",
			"source": map[string]any{"kind": "chat", "id": conv.ID},
			"match":  map[string]any{"types": []string{"chat.message.text"}},
			"action": map[string]any{
				"type":    store.TriggerActionMessage,
				"agentId": targetAgent.ID,
				"message": "check history",
				"history": map[string]any{"messages": 10},
			},
		})
		require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
		var body map[string]any
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		actionObj, ok := body["action"].(map[string]any)
		require.True(t, ok)
		histObj, ok := actionObj["history"].(map[string]any)
		require.True(t, ok, "created trigger response must echo action.history")
		assert.Equal(t, float64(10), histObj["messages"])
	})

	t.Run("valid since window on chat message action accepted", func(t *testing.T) {
		resp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, createPath, map[string]any{
			"name":   "h1-valid-since",
			"source": map[string]any{"kind": "chat", "id": conv.ID},
			"match":  map[string]any{"types": []string{"chat.message.text"}},
			"action": map[string]any{
				"type":    store.TriggerActionMessage,
				"agentId": targetAgent.ID,
				"message": "check history since",
				"history": map[string]any{"since": "2h"},
			},
		})
		require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	})

	t.Run("out-of-range and empty history rejected with 400", func(t *testing.T) {
		badCases := []struct {
			name    string
			history map[string]any
		}{
			{"empty", map[string]any{}},
			{"messages_zero", map[string]any{"messages": 0}},
			{"messages_negative", map[string]any{"messages": -1}},
			{"messages_over_50", map[string]any{"messages": 51}},
			{"since_over_24h", map[string]any{"since": "25h"}},
			{"since_negative", map[string]any{"since": "-10m"}},
			{"since_invalid", map[string]any{"since": "not-a-duration"}},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				resp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, createPath, map[string]any{
					"name":   "h1-bad-" + tc.name,
					"source": map[string]any{"kind": "chat", "id": conv.ID},
					"match":  map[string]any{"types": []string{"chat.message.text"}},
					"action": map[string]any{
						"type":    store.TriggerActionMessage,
						"agentId": targetAgent.ID,
						"message": "bad history",
						"history": tc.history,
					},
				})
				assert.Equal(t, http.StatusBadRequest, resp.Code, "case %s: %s", tc.name, resp.Body.String())
			})
		}
	})

	t.Run("non-chat source rejected with 400", func(t *testing.T) {
		resp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, createPath, map[string]any{
			"name":   "h1-non-chat",
			"source": map[string]any{"kind": "webhook", "id": ep.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"action": map[string]any{
				"type":    store.TriggerActionMessage,
				"agentId": targetAgent.ID,
				"message": "webhook with history",
				"history": map[string]any{"messages": 5},
			},
		})
		assert.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
	})

	t.Run("dispatch_agent rejects history at authoring with 400 history_unsupported_for_action", func(t *testing.T) {
		resp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, createPath, map[string]any{
			"name":   "h1-dispatch-agent-rejected",
			"source": map[string]any{"kind": "chat", "id": conv.ID},
			"match":  map[string]any{"types": []string{"chat.message.text"}},
			"action": map[string]any{
				"type":     store.TriggerActionDispatchAgent,
				"template": "default",
				"task":     "handle chat",
				"history":  map[string]any{"messages": 5},
			},
		})
		require.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
		assert.Contains(t, resp.Body.String(), "history_unsupported_for_action")
		assert.Contains(t, strings.ToLower(resp.Body.String()), "participant")
	})
}

// TestH1Oracle_VisibilityNonParticipantDeniedAndProceeds pins Scope 2 + §6.11(1a)
// and kills Mutants (1) (read as binder/hub) and (2) (denial => error/retry).
func TestH1Oracle_VisibilityNonParticipantDeniedAndProceeds(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-nonpart-target",
		Name:            "H1 NonPart Target",
		ProjectID:       projA.ID,
		Phase:           "running",
		Activity:        "idle",
		RuntimeBrokerID: "broker-h1",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(recDisp)

	// Group conversation where owner IS a participant, but targetAgent is NOT.
	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":h1-nonpart-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
		CreatedAt:   now.Add(-10 * time.Minute),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		JoinedAt:       now.Add(-10 * time.Minute),
	}))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		BoundBy:        owner.ID,
		CreatedAt:      now.Add(-10 * time.Minute),
	}))

	// Seed a preceding message with secret content that must NOT be leaked.
	const secretBody = "CONFIDENTIAL-PRIOR-MESSAGE-DO-NOT-LEAK"
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		Sender:         "user:alice",
		SenderID:       owner.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            secretBody,
		Type:           messages.TypeChat,
		CreatedAt:      now.Add(-2 * time.Minute),
	}))

	// Author chat trigger with history enabled.
	createResp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/projects/"+projA.ID+"/triggers", map[string]any{
		"name":   "h1-nonpart-trigger",
		"source": map[string]any{"kind": "chat", "id": conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": targetAgent.ID,
			"message": "Handle chat message",
			"history": map[string]any{"messages": 10},
		},
	})
	require.Equal(t, http.StatusCreated, createResp.Code, createResp.Body.String())

	// Seed triggering message + event.
	trigMsgID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             trigMsgID,
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		Sender:         "user:alice",
		SenderID:       owner.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            "triggering message",
		Type:           messages.TypeChat,
		CreatedAt:      now,
	}))
	snap := buildSampleTriggerChatSnapshot(t, conv.ID, projA.ID, trigMsgID, "alice", "triggering message")
	evID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  projA.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv.ID,
		DedupKey:   trigMsgID,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"kind": "text", "type": "chat", "origin": "user", "conversation_id": conv.ID},
		Payload:    `{"body":"triggering message","attachments":0}`,
		Facts:      string(snap),
		Origin:     "user",
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok, "store must implement store.DurableQueueStore")
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Queue:         durablequeue.NewQueue(dqs),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)
	qPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
	require.NoError(t, err)

	var handleRes durablequeue.Result
	auditRecs := h1CaptureSlogRecords(t, "trigger.chat.history_denied", func() {
		handleRes = disp.HandleItem(ctx, durablequeue.Item{
			Seq:       1,
			Kind:      trigger.EventQueueKind,
			DedupKey:  evID,
			ProjectID: projA.ID,
			Payload:   qPayload,
		}, nil)
	})

	// Fire must proceed without error/retry.
	require.True(t, handleRes.Done, "fire must proceed on history denial; err=%v", handleRes.Err)
	recDisp.mu.Lock()
	require.Len(t, recDisp.calls, 1, "message must still be delivered when history is denied")
	rendered := recDisp.calls[0].StructuredMessage.DeliveryText
	recDisp.mu.Unlock()

	assert.NotContains(t, rendered, secretBody, "denied history must never leak into delivered envelope")
	envMap := extractDeliveryEnvelopeJSON(t, rendered)
	evObj := envMap["event"].(map[string]any)
	extObj := evObj["external_payload"].(map[string]any)
	assert.NotContains(t, extObj, "history", "denied history must omit external_payload.history")

	// Content-free audit record emitted with reason_class=not_participant.
	require.NotEmpty(t, auditRecs, "expected trigger.chat.history_denied audit record")
	assert.Equal(t, "not_participant", auditRecs[0]["reason_class"])
	assert.Equal(t, evID, auditRecs[0]["event_id"])
	auditJSON, _ := json.Marshal(auditRecs[0])
	assert.NotContains(t, string(auditJSON), secretBody, "audit record must be content-free")
}

// TestH1Oracle_ParticipantReceivesBoundedHistoryAndExclusions pins Scope 3, 4, 5
// and kills Mutants (3) (triggering message included), (5) (content persisted on fire row),
// and (6) (history merged into Facts).
func TestH1Oracle_ParticipantReceivesBoundedHistoryAndExclusions(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-part-target",
		Name:            "H1 Part Target",
		ProjectID:       projA.ID,
		Phase:           "running",
		Activity:        "idle",
		RuntimeBrokerID: "broker-h1",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(recDisp)

	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":h1-part-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
		CreatedAt:   now.Add(-30 * time.Minute),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		JoinedAt:       now.Add(-30 * time.Minute),
	}))
	// Add targetAgent as a participant!
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    targetAgent.ID,
		JoinedAt:       now.Add(-30 * time.Minute),
	}))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		BoundBy:        owner.ID,
		CreatedAt:      now.Add(-30 * time.Minute),
	}))

	// Seed messages: 3 valid preceding + excluded system, reaction-notice, fanout copy, held, triggering, and post-trigger.
	mkMsg := func(id, sender, senderID, body, msgType, dispatchState string, fanout bool, at time.Time) {
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:             id,
			ProjectID:      projA.ID,
			ConversationID: conv.ID,
			Sender:         sender,
			SenderID:       senderID,
			Recipient:      "conversation:" + conv.ID,
			RecipientID:    conv.ID,
			Msg:            body,
			Type:           msgType,
			DispatchState:  dispatchState,
			FanoutCopy:     fanout,
			CreatedAt:      at,
		}))
	}

	m1ID := uuid.NewString()
	m2ID := uuid.NewString()
	m3ID := uuid.NewString()
	trigMsgID := uuid.NewString()

	mkMsg(m1ID, "user:alice", owner.ID, "first-history-msg", messages.TypeChat, store.MessageDispatchNoRecipient, false, now.Add(-10*time.Minute))
	mkMsg(uuid.NewString(), "system:hub", "SYSTEM", "excluded-system-msg", messages.TypeSystem, store.MessageDispatchNoRecipient, false, now.Add(-9*time.Minute))
	mkMsg(uuid.NewString(), "user:alice", owner.ID, "excluded-reaction-row", messages.TypeReaction, store.MessageDispatchNoRecipient, false, now.Add(-8*time.Minute-30*time.Second))
	mkMsg(uuid.NewString(), "user:alice", owner.ID, "excluded-reaction-notice", messages.TypeReactionNotice, store.MessageDispatchDelivered, false, now.Add(-8*time.Minute))
	mkMsg(uuid.NewString(), "user:alice", owner.ID, "excluded-fanout-copy", messages.TypeMention, store.MessageDispatchDelivered, true, now.Add(-7*time.Minute))
	mkMsg(uuid.NewString(), "user:alice", owner.ID, "excluded-held-msg", messages.TypeChat, store.MessageDispatchAwaitingSession, false, now.Add(-6*time.Minute))
	mkMsg(m2ID, "agent:helper", uuid.NewString(), "second-history-msg", messages.TypeInstruction, store.MessageDispatchDelivered, false, now.Add(-5*time.Minute))
	mkMsg(m3ID, "user:bob", uuid.NewString(), "third-history-msg", messages.TypeChat, store.MessageDispatchNoRecipient, false, now.Add(-1*time.Minute))
	mkMsg(trigMsgID, "user:alice", owner.ID, "TRIGGERING-MSG-MUST-NOT-BE-IN-HISTORY", messages.TypeChat, store.MessageDispatchNoRecipient, false, now)
	mkMsg(uuid.NewString(), "user:alice", owner.ID, "FUTURE-MSG-AFTER-TRIGGER", messages.TypeChat, store.MessageDispatchNoRecipient, false, now.Add(1*time.Minute))

	createResp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/projects/"+projA.ID+"/triggers", map[string]any{
		"name":   "h1-part-trigger",
		"source": map[string]any{"kind": "chat", "id": conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": targetAgent.ID,
			"message": "Handle chat with history",
			"history": map[string]any{"messages": 10},
		},
	})
	require.Equal(t, http.StatusCreated, createResp.Code, createResp.Body.String())
	var createdTr map[string]any
	require.NoError(t, json.Unmarshal(createResp.Body.Bytes(), &createdTr))
	trID := createdTr["id"].(string)

	snap := buildSampleTriggerChatSnapshot(t, conv.ID, projA.ID, trigMsgID, "alice", "TRIGGERING-MSG-MUST-NOT-BE-IN-HISTORY")
	evID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  projA.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv.ID,
		DedupKey:   trigMsgID,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"kind": "text", "type": "chat", "origin": "user", "conversation_id": conv.ID},
		Payload:    `{"body":"TRIGGERING-MSG-MUST-NOT-BE-IN-HISTORY","attachments":0}`,
		Facts:      string(snap),
		Origin:     "user",
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok, "store must implement store.DurableQueueStore")
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Queue:         durablequeue.NewQueue(dqs),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)
	qPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
	require.NoError(t, err)
	handleRes := disp.HandleItem(ctx, durablequeue.Item{
		Seq:       1,
		Kind:      trigger.EventQueueKind,
		DedupKey:  evID,
		ProjectID: projA.ID,
		Payload:   qPayload,
	}, nil)
	require.True(t, handleRes.Done, "err=%v", handleRes.Err)

	recDisp.mu.Lock()
	require.Len(t, recDisp.calls, 1)
	rendered := recDisp.calls[0].StructuredMessage.DeliveryText
	recDisp.mu.Unlock()

	// Must carry untrusted framing intro for external_payload.history.
	assert.Contains(t, rendered, "external_payload.history")
	assert.Contains(t, strings.ToLower(rendered), "untrusted")

	envMap := extractDeliveryEnvelopeJSON(t, rendered)
	evObj := envMap["event"].(map[string]any)
	extObj := evObj["external_payload"].(map[string]any)
	histRaw, ok := extObj["history"].([]any)
	require.True(t, ok, "external_payload.history must be a JSON array")
	require.Len(t, histRaw, 3, "only the 3 valid preceding messages should be included")

	// Verify chronological order + exact trigger_chat-scope fields ONLY (no message_id, no sender_id).
	wantBodies := []string{"first-history-msg", "second-history-msg", "third-history-msg"}
	wantKinds := []string{"user", "agent", "user"}
	wantSlugs := []string{"alice", "helper", "bob"}
	for i, item := range histRaw {
		entry := item.(map[string]any)
		assert.Equal(t, wantBodies[i], entry["body"])
		assert.Equal(t, wantKinds[i], entry["sender_kind"])
		assert.Equal(t, wantSlugs[i], entry["sender_slug"])
		assert.NotEmpty(t, entry["created_at"])
		assert.NotContains(t, entry, "message_id", "history entry must not expose message_id (§6.11(2))")
		assert.NotContains(t, entry, "sender_id", "history entry must not expose sender_id (§6.11(2))")
		assert.NotContains(t, entry, "id", "history entry must not expose id")
	}

	// Facts must NEVER contain history (kills Mutant (6)).
	factsObj, hasFacts := evObj["facts"].(map[string]any)
	require.True(t, hasFacts)
	assert.NotContains(t, factsObj, "history", "history must never be merged into facts")

	// Fire row stores only history_included + history_bytes, never content (kills Mutant (5)).
	firesResp := doChatTriggerOracleReq(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projA.ID+"/triggers/"+trID+"/history", nil)
	require.Equal(t, http.StatusOK, firesResp.Code, firesResp.Body.String())
	var histResp map[string]any
	require.NoError(t, json.Unmarshal(firesResp.Body.Bytes(), &histResp))
	fires := histResp["fires"].([]any)
	require.Len(t, fires, 1)
	fireObj := fires[0].(map[string]any)
	assert.Equal(t, float64(3), fireObj["historyIncluded"])
	assert.Greater(t, fireObj["historyBytes"].(float64), float64(0))
	assert.NotContains(t, firesResp.Body.String(), "first-history-msg", "fire history API must never contain message content")

	// Also verify raw SQLite trigger_fires row contains zero history body text.
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok)
	var rowDump string
	err = dbProvider.DB().QueryRowContext(ctx,
		`SELECT coalesce(error,'') || '|' || coalesce(result_ref,'') || '|' || coalesce(rule_trace,'') FROM trigger_fires WHERE trigger_id = ?`,
		trID,
	).Scan(&rowDump)
	require.NoError(t, err)
	assert.NotContains(t, rowDump, "first-history-msg")
}

// TestH1Oracle_BoundsTruncationAnd64KiBCap pins Scope 4 + §6.11(3)
// and kills Mutant (4) (no byte cap).
func TestH1Oracle_BoundsTruncationAnd64KiBCap(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-cap-target",
		Name:            "H1 Cap Target",
		ProjectID:       projA.ID,
		Phase:           "running",
		Activity:        "idle",
		RuntimeBrokerID: "broker-h1",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(recDisp)

	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":h1-cap-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
		CreatedAt:   now.Add(-2 * time.Hour),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "user", PrincipalID: owner.ID, JoinedAt: now.Add(-2 * time.Hour),
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: targetAgent.ID, JoinedAt: now.Add(-2 * time.Hour),
	}))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID, BoundBy: owner.ID, CreatedAt: now.Add(-2 * time.Hour),
	}))

	// Seed 10 messages of 10 KiB each (~100 KiB total > 64 KiB cap), plus newest message > 16 KiB to test per-message body cap.
	for i := 0; i < 10; i++ {
		marker := "OLD-" + string(rune('A'+i)) + "-"
		body := marker + strings.Repeat("x", 10*1024-len(marker))
		if i == 9 {
			// Newest preceding message exceeds MaxBodyBytes (16 KiB).
			body = "NEWEST-" + strings.Repeat("z", rulefacts.MaxBodyBytes+2048)
		}
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      projA.ID,
			ConversationID: conv.ID,
			Sender:         "user:alice",
			SenderID:       owner.ID,
			Recipient:      "conversation:" + conv.ID,
			RecipientID:    conv.ID,
			Msg:            body,
			Type:           messages.TypeChat,
			DispatchState:  store.MessageDispatchNoRecipient,
			CreatedAt:      now.Add(-time.Duration(10-i) * time.Minute),
		}))
	}

	createResp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/projects/"+projA.ID+"/triggers", map[string]any{
		"name":   "h1-cap-trigger",
		"source": map[string]any{"kind": "chat", "id": conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": targetAgent.ID,
			"message": "Handle large history",
			"history": map[string]any{"messages": 50},
		},
	})
	require.Equal(t, http.StatusCreated, createResp.Code, createResp.Body.String())

	trigMsgID := uuid.NewString()
	snap := buildSampleTriggerChatSnapshot(t, conv.ID, projA.ID, trigMsgID, "alice", "trigger")
	evID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  projA.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv.ID,
		DedupKey:   trigMsgID,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"kind": "text", "type": "chat", "origin": "user", "conversation_id": conv.ID},
		Payload:    `{"body":"trigger","attachments":0}`,
		Facts:      string(snap),
		Origin:     "user",
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok, "store must implement store.DurableQueueStore")
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Queue:         durablequeue.NewQueue(dqs),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)
	qPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
	require.NoError(t, err)
	handleRes := disp.HandleItem(ctx, durablequeue.Item{
		Seq: 1, Kind: trigger.EventQueueKind, DedupKey: evID, ProjectID: projA.ID, Payload: qPayload,
	}, nil)
	require.True(t, handleRes.Done, "err=%v", handleRes.Err)

	recDisp.mu.Lock()
	require.Len(t, recDisp.calls, 1)
	delivered := recDisp.calls[0].StructuredMessage
	recDisp.mu.Unlock()

	// Total serialized EventBody must fit maxHeadlessEventFileBytes (64 KiB).
	assert.LessOrEqual(t, len(delivered.Event), maxHeadlessEventFileBytes, "serialized event body must fit 64 KiB budget")

	envMap := extractDeliveryEnvelopeJSON(t, delivered.DeliveryText)
	evObj := envMap["event"].(map[string]any)
	extObj := evObj["external_payload"].(map[string]any)
	assert.Equal(t, true, extObj["truncated"], "truncated must be true when oldest messages were dropped")
	omittedVal, hasOmitted := extObj["history_omitted_count"].(float64)
	require.True(t, hasOmitted, "history_omitted_count must be present when truncated")
	assert.Greater(t, omittedVal, float64(0), "history_omitted_count must be > 0")

	histRaw := extObj["history"].([]any)
	require.NotEmpty(t, histRaw)
	require.Less(t, len(histRaw), 10, "some older messages must have been dropped")

	// Oldest-first truncation: newest message must survive, oldest must be dropped.
	lastEntry := histRaw[len(histRaw)-1].(map[string]any)
	lastBody := lastEntry["body"].(string)
	assert.True(t, strings.HasPrefix(lastBody, "NEWEST-"), "newest message must be preserved")
	assert.LessOrEqual(t, len(lastBody), rulefacts.MaxBodyBytes, "per-message body must be capped at MaxBodyBytes (16 KiB)")
	firstEntry := histRaw[0].(map[string]any)
	assert.False(t, strings.HasPrefix(firstEntry["body"].(string), "OLD-A-"), "oldest message must be dropped first")
}

// TestH1Oracle_RetryReReadsUnderLiveVisibility pins retry/redrive behaviour:
// history is re-read at retry time under the target agent's live visibility.
func TestH1Oracle_RetryReReadsUnderLiveVisibility(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Start with target agent stopped so offline: queue parks the fire in waiting.
	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-retry-target",
		Name:            "H1 Retry Target",
		ProjectID:       projA.ID,
		Phase:           "stopped",
		Activity:        "idle",
		RuntimeBrokerID: "broker-h1",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(recDisp)

	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":h1-retry-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
		CreatedAt:   now.Add(-20 * time.Minute),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "user", PrincipalID: owner.ID, JoinedAt: now.Add(-20 * time.Minute),
	}))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID, BoundBy: owner.ID, CreatedAt: now.Add(-20 * time.Minute),
	}))

	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		Sender:         "user:alice",
		SenderID:       owner.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            "retry-visible-history-msg",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		CreatedAt:      now.Add(-5 * time.Minute),
	}))

	createResp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/projects/"+projA.ID+"/triggers", map[string]any{
		"name":   "h1-retry-trigger",
		"source": map[string]any{"kind": "chat", "id": conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": targetAgent.ID,
			"message": "Queued chat message",
			"offline": "queue",
			"history": map[string]any{"messages": 10},
		},
	})
	require.Equal(t, http.StatusCreated, createResp.Code, createResp.Body.String())
	var createdTr map[string]any
	require.NoError(t, json.Unmarshal(createResp.Body.Bytes(), &createdTr))
	trID := createdTr["id"].(string)

	trigMsgID := uuid.NewString()
	snap := buildSampleTriggerChatSnapshot(t, conv.ID, projA.ID, trigMsgID, "alice", "queued trigger")
	evID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  projA.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv.ID,
		DedupKey:   trigMsgID,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"kind": "text", "type": "chat", "origin": "user", "conversation_id": conv.ID},
		Payload:    `{"body":"queued trigger","attachments":0}`,
		Facts:      string(snap),
		Origin:     "user",
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok, "store must implement store.DurableQueueStore")
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Queue:         durablequeue.NewQueue(dqs),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)
	qPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
	require.NoError(t, err)
	res1 := disp.HandleItem(ctx, durablequeue.Item{
		Seq: 1, Kind: trigger.EventQueueKind, DedupKey: evID, ProjectID: projA.ID, Payload: qPayload,
	}, nil)
	require.True(t, res1.Done, "err=%v", res1.Err)

	// Confirm parked in waiting.
	firesList, err := s.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: trID}, store.ListOptions{Limit: 5})
	require.NoError(t, err)
	require.Len(t, firesList.Items, 1)
	require.Equal(t, store.TriggerFireStatusWaiting, firesList.Items[0].Status)
	fireID := firesList.Items[0].ID

	// Now bring target agent online AND add it as a participant before retry.
	require.NoError(t, s.UpdateAgentStatus(ctx, targetAgent.ID, store.AgentStatusUpdate{
		Phase:    "running",
		Activity: "idle",
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: targetAgent.ID, JoinedAt: now,
	}))

	retryPayload, err := json.Marshal(trigger.FireRetryQueuePayload{
		Version: trigger.FireRetryQueuePayloadVersion,
		FireID:  fireID,
	})
	require.NoError(t, err)
	res2 := disp.HandleFireRetryItem(ctx, durablequeue.Item{
		Seq: 2, Kind: trigger.FireRetryQueueKind, DedupKey: fireID, ProjectID: projA.ID, Payload: retryPayload,
	}, nil)
	require.True(t, res2.Done, "retry must succeed; err=%v", res2.Err)

	recDisp.mu.Lock()
	require.Len(t, recDisp.calls, 1)
	rendered := recDisp.calls[0].StructuredMessage.DeliveryText
	recDisp.mu.Unlock()

	envMap := extractDeliveryEnvelopeJSON(t, rendered)
	evObj := envMap["event"].(map[string]any)
	extObj := evObj["external_payload"].(map[string]any)
	histRaw, ok := extObj["history"].([]any)
	require.True(t, ok, "retry must re-read history under target agent's live visibility")
	require.Len(t, histRaw, 1)
	assert.Equal(t, "retry-visible-history-msg", histRaw[0].(map[string]any)["body"])
}

// TestH1Oracle_EnvelopeGoldenAndSinceWindow pins the deterministic JSON shape
// of external_payload.history[] and verifies the `since` duration cutoff.
func TestH1Oracle_EnvelopeGoldenAndSinceWindow(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-golden-target",
		Name:            "H1 Golden Target",
		ProjectID:       projA.ID,
		Phase:           "running",
		Activity:        "idle",
		RuntimeBrokerID: "broker-h1",
		Created:         base.Add(-3 * time.Hour),
		Updated:         base.Add(-3 * time.Hour),
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(recDisp)

	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":h1-golden-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
		CreatedAt:   base.Add(-3 * time.Hour),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "user", PrincipalID: owner.ID, JoinedAt: base.Add(-3 * time.Hour),
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: targetAgent.ID, JoinedAt: base.Add(-3 * time.Hour),
	}))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID, BoundBy: owner.ID, CreatedAt: base.Add(-3 * time.Hour),
	}))

	// One message outside since=1h (-2h) and one inside since=1h (-15m).
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID,
		Sender: "user:alice", SenderID: owner.ID, Recipient: "conversation:" + conv.ID, RecipientID: conv.ID,
		Msg: "too-old-message", Type: messages.TypeChat, DispatchState: store.MessageDispatchNoRecipient,
		CreatedAt: base.Add(-2 * time.Hour),
	}))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID,
		Sender: "user:alice", SenderID: owner.ID, Recipient: "conversation:" + conv.ID, RecipientID: conv.ID,
		Msg: "recent-within-1h", Type: messages.TypeChat, DispatchState: store.MessageDispatchNoRecipient,
		CreatedAt: base.Add(-15 * time.Minute),
	}))

	createResp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/projects/"+projA.ID+"/triggers", map[string]any{
		"name":   "h1-since-golden",
		"source": map[string]any{"kind": "chat", "id": conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": targetAgent.ID,
			"message": "Since window check",
			"history": map[string]any{"since": "1h"},
		},
	})
	require.Equal(t, http.StatusCreated, createResp.Code, createResp.Body.String())

	trigMsgID := uuid.NewString()
	snap := buildSampleTriggerChatSnapshot(t, conv.ID, projA.ID, trigMsgID, "alice", "now-msg")
	evID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  projA.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv.ID,
		DedupKey:   trigMsgID,
		OccurredAt: base,
		ReceivedAt: base,
		Attributes: map[string]string{"kind": "text", "type": "chat", "origin": "user", "conversation_id": conv.ID},
		Payload:    `{"body":"now-msg","attachments":0}`,
		Facts:      string(snap),
		Origin:     "user",
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  base,
	}))

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok, "store must implement store.DurableQueueStore")
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Queue:         durablequeue.NewQueue(dqs),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)
	qPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
	require.NoError(t, err)
	res := disp.HandleItem(ctx, durablequeue.Item{
		Seq: 1, Kind: trigger.EventQueueKind, DedupKey: evID, ProjectID: projA.ID, Payload: qPayload,
	}, nil)
	require.True(t, res.Done, "err=%v", res.Err)

	recDisp.mu.Lock()
	require.Len(t, recDisp.calls, 1)
	rendered := recDisp.calls[0].StructuredMessage.DeliveryText
	recDisp.mu.Unlock()

	envMap := extractDeliveryEnvelopeJSON(t, rendered)
	evObj := envMap["event"].(map[string]any)
	extObj := evObj["external_payload"].(map[string]any)
	histRaw, ok := extObj["history"].([]any)
	require.True(t, ok, "external_payload.history must be present")
	require.Len(t, histRaw, 1, "only the message within 1h should be included")

	gotJSON, err := json.Marshal(histRaw)
	require.NoError(t, err)
	wantJSON := `[{"body":"recent-within-1h","created_at":"2026-12-07T11:45:00Z","sender_kind":"user","sender_slug":"alice"}]`
	assert.JSONEq(t, wantJSON, string(gotJSON), "external_payload.history[] must match canonical golden schema")
}

// TestH1Oracle_StoreErrorOmitsHistoryAndProceeds pins Scope 3:
// a store error on history read omits history, emits a content-free WARN
// (trigger.chat.history_denied with reason_class=store_error), and lets the fire succeed.
func TestH1Oracle_StoreErrorOmitsHistoryAndProceeds(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListMessages: func(ctx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error) {
				if f.Active() {
					return nil, assert.AnError
				}
				return inner.ListMessages(ctx, filter, opts)
			},
		}
	})
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-err-target",
		Name:            "H1 Err Target",
		ProjectID:       projA.ID,
		Phase:           "running",
		Activity:        "idle",
		RuntimeBrokerID: "broker-h1",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(recDisp)

	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":h1-err-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
		CreatedAt:   now.Add(-10 * time.Minute),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "user", PrincipalID: owner.ID, JoinedAt: now.Add(-10 * time.Minute),
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: targetAgent.ID, JoinedAt: now.Add(-10 * time.Minute),
	}))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID, BoundBy: owner.ID, CreatedAt: now.Add(-10 * time.Minute),
	}))

	createResp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/projects/"+projA.ID+"/triggers", map[string]any{
		"name":   "h1-err-trigger",
		"source": map[string]any{"kind": "chat", "id": conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": targetAgent.ID,
			"message": "Handle store fault",
			"history": map[string]any{"messages": 5},
		},
	})
	require.Equal(t, http.StatusCreated, createResp.Code, createResp.Body.String())

	trigMsgID := uuid.NewString()
	snap := buildSampleTriggerChatSnapshot(t, conv.ID, projA.ID, trigMsgID, "alice", "store-err-trigger")
	evID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  projA.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv.ID,
		DedupKey:   trigMsgID,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"kind": "text", "type": "chat", "origin": "user", "conversation_id": conv.ID},
		Payload:    `{"body":"store-err-trigger","attachments":0}`,
		Facts:      string(snap),
		Origin:     "user",
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}))

	// Arm the ListMessages store fault right before firing.
	fault.Arm()

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok, "store must implement store.DurableQueueStore")
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Queue:         durablequeue.NewQueue(dqs),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)
	qPayload, err := json.Marshal(trigger.EventQueuePayload{Version: trigger.EventQueuePayloadVersion, EventID: evID})
	require.NoError(t, err)

	var res durablequeue.Result
	auditRecs := h1CaptureSlogRecords(t, "trigger.chat.history_denied", func() {
		res = disp.HandleItem(ctx, durablequeue.Item{
			Seq: 1, Kind: trigger.EventQueueKind, DedupKey: evID, ProjectID: projA.ID, Payload: qPayload,
		}, nil)
	})
	require.True(t, res.Done, "store error on history must not fail the fire; err=%v", res.Err)

	recDisp.mu.Lock()
	require.Len(t, recDisp.calls, 1)
	rendered := recDisp.calls[0].StructuredMessage.DeliveryText
	recDisp.mu.Unlock()

	envMap := extractDeliveryEnvelopeJSON(t, rendered)
	evObj := envMap["event"].(map[string]any)
	extObj := evObj["external_payload"].(map[string]any)
	assert.NotContains(t, extObj, "history", "store error must omit external_payload.history")
	require.NotEmpty(t, auditRecs, "expected trigger.chat.history_denied WARN on store error")
	assert.Equal(t, "store_error", auditRecs[0]["reason_class"])
	assert.Equal(t, evID, auditRecs[0]["event_id"])
}

// TestH1Oracle_SecurityLow_DeletedTarget pins security finding L2:
// a soft-deleted target agent receives 0 history + a read_denied audit even if
// still listed as a participant.
func TestH1Oracle_SecurityLow_DeletedTarget(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	deletedAt := now.Add(-time.Minute)
	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-deleted-target",
		Name:            "H1 Deleted Target",
		ProjectID:       projA.ID,
		Phase:           "stopped",
		RuntimeBrokerID: "broker-h1",
		DeletedAt:       deletedAt,
		Created:         now.Add(-10 * time.Minute),
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	conv := &store.Conversation{
		ID: uuid.NewString(), Kind: "group", Surface: "native",
		ExternalRef: "thread:" + projA.ID + ":h1-del-group", ProjectID: &projA.ID, DriftState: "active", CreatedAt: now.Add(-10 * time.Minute),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: targetAgent.ID, JoinedAt: now.Add(-10 * time.Minute),
	}))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID,
		Sender: "user:alice", SenderID: owner.ID, Recipient: "conversation:" + conv.ID, RecipientID: conv.ID,
		Msg: "should-not-leak-to-deleted", Type: messages.TypeChat, DispatchState: store.MessageDispatchNoRecipient, CreatedAt: now.Add(-2 * time.Minute),
	}))

	evID := uuid.NewString()
	req := hubfire.FireRequest{
		ProjectID: projA.ID,
		Authority: hubfire.RecordedAuthority{DefinitionKind: hubfire.DefinitionKindTrigger, FireID: uuid.NewString()},
		Event: &hubfire.FireEvent{
			ID: evID, ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv.ID,
			Type: "chat.message.text", OccurredAt: now, Payload: []byte(`{"body":"hi"}`),
		},
	}
	sm := messages.NewSystemMessage("trigger", "agent:"+targetAgent.Slug, "hi", messages.SystemCategoryTrigger)
	require.NoError(t, ApplyDispatchedEventEnvelope(sm, req))

	var inc, hBytes int
	var trunc bool
	auditRecs := h1CaptureSlogRecords(t, "trigger.chat.history_denied", func() {
		inc, hBytes, trunc = attachDispatchedChatHistory(ctx, srv, targetAgent, MessageEventPayload{
			AgentID: targetAgent.ID, Message: "hi", History: &MessageHistorySpec{Messages: 5},
		}, req, sm)
	})
	assert.Equal(t, 0, inc)
	assert.Equal(t, 0, hBytes)
	assert.False(t, trunc)
	assert.NotContains(t, string(sm.Event), "should-not-leak-to-deleted")
	require.NotEmpty(t, auditRecs)
	assert.Equal(t, "read_denied", auditRecs[0]["reason_class"])
}

// TestH1Oracle_SecurityLow_InvalidStoredSince pins security finding L3:
// a corrupt stored history.since fails closed (0 history + store_error audit)
// with no fallback to maxCount.
func TestH1Oracle_SecurityLow_InvalidStoredSince(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	targetAgent := &store.Agent{
		ID: uuid.NewString(), Slug: "h1-since-target", Name: "H1 Since Target",
		ProjectID: projA.ID, Phase: "running", Activity: "idle", RuntimeBrokerID: "broker-h1", Created: now, Updated: now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	conv := &store.Conversation{
		ID: uuid.NewString(), Kind: "group", Surface: "native",
		ExternalRef: "thread:" + projA.ID + ":h1-since-err-group", ProjectID: &projA.ID, DriftState: "active", CreatedAt: now.Add(-10 * time.Minute),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: targetAgent.ID, JoinedAt: now.Add(-10 * time.Minute),
	}))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID,
		Sender: "user:alice", SenderID: owner.ID, Recipient: "conversation:" + conv.ID, RecipientID: conv.ID,
		Msg: "should-not-fallback-to-maxcount", Type: messages.TypeChat, DispatchState: store.MessageDispatchNoRecipient, CreatedAt: now.Add(-2 * time.Minute),
	}))

	evID := uuid.NewString()
	req := hubfire.FireRequest{
		ProjectID: projA.ID,
		Authority: hubfire.RecordedAuthority{DefinitionKind: hubfire.DefinitionKindTrigger, FireID: uuid.NewString()},
		Event: &hubfire.FireEvent{
			ID: evID, ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv.ID,
			Type: "chat.message.text", OccurredAt: now, Payload: []byte(`{"body":"hi"}`),
		},
	}
	sm := messages.NewSystemMessage("trigger", "agent:"+targetAgent.Slug, "hi", messages.SystemCategoryTrigger)
	require.NoError(t, ApplyDispatchedEventEnvelope(sm, req))

	var inc int
	auditRecs := h1CaptureSlogRecords(t, "trigger.chat.history_denied", func() {
		inc, _, _ = attachDispatchedChatHistory(ctx, srv, targetAgent, MessageEventPayload{
			AgentID: targetAgent.ID, Message: "hi", History: &MessageHistorySpec{Since: "corrupt-duration"},
		}, req, sm)
	})
	assert.Equal(t, 0, inc, "corrupt stored since must fail closed with 0 history")
	assert.NotContains(t, string(sm.Event), "should-not-fallback-to-maxcount")
	require.NotEmpty(t, auditRecs)
	assert.Equal(t, "store_error", auditRecs[0]["reason_class"])
}

// TestH1Oracle_SecurityLow_RedriveNormalizedPayload pins security finding L1:
// enrichHeldTriggerMessage uses the normalized payload from trigger.Actions(*tr)
// (including legacy scalar-action rows where tr.Actions is empty) and emits a
// store_error audit if GetAgent fails.
func TestH1Oracle_SecurityLow_RedriveNormalizedPayload(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	targetAgent := &store.Agent{
		ID: uuid.NewString(), Slug: "h1-redrive-target", Name: "H1 Redrive Target",
		ProjectID: projA.ID, Phase: "running", Activity: "idle", RuntimeBrokerID: "broker-h1", Created: now, Updated: now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	conv := &store.Conversation{
		ID: uuid.NewString(), Kind: "group", Surface: "native",
		ExternalRef: "thread:" + projA.ID + ":h1-redrive-group", ProjectID: &projA.ID, DriftState: "active", CreatedAt: now.Add(-10 * time.Minute),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: targetAgent.ID, JoinedAt: now.Add(-10 * time.Minute),
	}))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: conv.ID,
		Sender: "user:alice", SenderID: owner.ID, Recipient: "conversation:" + conv.ID, RecipientID: conv.ID,
		Msg: "redrive-normalized-history-msg", Type: messages.TypeChat, DispatchState: store.MessageDispatchNoRecipient, CreatedAt: now.Add(-2 * time.Minute),
	}))

	// Seed a legacy scalar-action trigger (Actions == nil, ActionPayload carries history).
	payloadBytes, err := json.Marshal(MessageEventPayload{
		AgentID: targetAgent.ID, AgentName: targetAgent.Slug, Message: "redriven",
		History: &MessageHistorySpec{Messages: 5},
	})
	require.NoError(t, err)
	tr := &store.Trigger{
		ID: uuid.NewString(), ProjectID: projA.ID, Name: "h1-legacy-scalar-redrive",
		SourceKind: store.TriggerSourceKindChat, SourceID: conv.ID,
		MatchTypes: []string{"chat.message.text"},
		ActionType: store.TriggerActionMessage, ActionPayload: string(payloadBytes),
		SubjectDialect: "cel", SubjectMode: store.TriggerSubjectModeNew,
		Status: store.TriggerStatusActive, CreatedAt: now, UpdatedAt: now,
		InitiatorAttribution: store.InitiatorAttribution{AuthorizationRevision: 1},
	}
	require.NoError(t, s.CreateTrigger(ctx, tr))

	trigMsgID := uuid.NewString()
	snap := buildSampleTriggerChatSnapshot(t, conv.ID, projA.ID, trigMsgID, "alice", "redrive-trigger")
	evID := uuid.NewString()
	require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID: evID, ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv.ID,
		Type: "chat.message.text", Subject: "chat:" + conv.ID, DedupKey: trigMsgID,
		OccurredAt: now, ReceivedAt: now, Payload: `{"body":"redrive-trigger"}`, Facts: string(snap),
		Origin: "user", Status: store.TriggerEventStatusProcessed, CreatedAt: now,
	}))
	fire := &store.TriggerFire{
		ID: uuid.NewString(), ProjectID: projA.ID, TriggerID: tr.ID, EventID: evID,
		Subject: "chat:" + conv.ID, ActionType: store.TriggerActionMessage, ActionIndex: 0,
		Status: store.TriggerFireStatusFired, LeaseUntil: now.Add(time.Minute), StartedAt: now, CreatedAt: now,
		InitiatorAttribution: store.InitiatorAttribution{AuthorizationRevision: 1},
	}
	_, _, err = s.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)

	// Force legacy empty Actions column in SQLite so tr.Actions is empty and only trigger.Actions(*tr) sees ActionPayload.
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok)
	_, err = dbProvider.DB().ExecContext(ctx, `UPDATE triggers SET actions = '' WHERE id = ?`, tr.ID)
	require.NoError(t, err)

	sm := messages.NewSystemMessage("trigger", "agent:"+targetAgent.Slug, "redriven", messages.SystemCategoryTrigger)
	sm.RecipientID = targetAgent.ID
	failReason, enrichErr := srv.enrichHeldTriggerMessage(ctx, &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, TriggerFireID: fire.ID, RecipientID: targetAgent.ID,
	}, sm)
	require.NoError(t, enrichErr)
	require.Empty(t, failReason)
	assert.Contains(t, string(sm.Event), "redrive-normalized-history-msg",
		"enrichHeldTriggerMessage must use trigger.Actions(*tr) normalized payload so legacy scalar triggers attach history")
}

// TestH1Oracle_SecurityLow_MasksCallerAuthzMemo pins O2 (and kills mutant M5):
// attachDispatchedChatHistory masks any caller-installed AuthzInputMemo and
// DelegationEdgesMemo on ctx via maskAllAuthzMemo(ctx) so caller authz memos
// are never observed by target-agent authorization or message reads.
func TestH1Oracle_SecurityLow_MasksCallerAuthzMemo(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	var (
		getProjectCalls        int
		getProjectSawInputMemo bool
		getProjectSawEdgesMemo bool
		listMessagesCalls      int
		listMessagesSawInput   bool
		listMessagesSawEdges   bool
	)
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetProject: func(callCtx context.Context, id string) (*store.Project, error) {
				getProjectCalls++
				if authzInputMemoFromContext(callCtx) != nil {
					getProjectSawInputMemo = true
				}
				if delegationEdgesMemoFromContext(callCtx) != nil {
					getProjectSawEdgesMemo = true
				}
				return inner.GetProject(callCtx, id)
			},
			OnListMessages: func(callCtx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error) {
				listMessagesCalls++
				if authzInputMemoFromContext(callCtx) != nil {
					listMessagesSawInput = true
				}
				if delegationEdgesMemoFromContext(callCtx) != nil {
					listMessagesSawEdges = true
				}
				return inner.ListMessages(callCtx, filter, opts)
			},
		}
	})

	projA := &store.Project{
		ID:      uuid.NewString(),
		Name:    "H1 Memo Project",
		Slug:    "h1-memo-project",
		Created: now,
		Updated: now,
	}
	require.NoError(t, s.CreateProject(ctx, projA))

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "h1-memo-owner@example.com",
		DisplayName: "H1 Memo Owner",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     now,
	}
	require.NoError(t, s.CreateUser(ctx, owner))

	targetAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "h1-memo-target",
		Name:            "H1 Memo Target",
		ProjectID:       projA.ID,
		Phase:           "running",
		Activity:        "idle",
		RuntimeBrokerID: "broker-h1",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":h1-memo-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
		CreatedAt:   now.Add(-10 * time.Minute),
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: conv.ID, PrincipalKind: "agent", PrincipalID: targetAgent.ID, JoinedAt: now.Add(-10 * time.Minute),
	}))
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		Sender:         "user:alice",
		SenderID:       owner.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            "memo-masked-history-msg",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		CreatedAt:      now.Add(-2 * time.Minute),
	}))

	// Install a caller authz memo on ctx and prove non-vacuity before calling.
	mctx := withAuthzInputMemo(ctx)
	require.NotNil(t, authzInputMemoFromContext(mctx), "non-vacuity: caller ctx must carry AuthzInputMemo")
	require.NotNil(t, delegationEdgesMemoFromContext(mctx), "non-vacuity: caller ctx must carry DelegationEdgesMemo")

	evID := uuid.NewString()
	req := hubfire.FireRequest{
		ProjectID: projA.ID,
		Authority: hubfire.RecordedAuthority{DefinitionKind: hubfire.DefinitionKindTrigger, FireID: uuid.NewString()},
		Event: &hubfire.FireEvent{
			ID: evID, ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv.ID,
			Type: "chat.message.text", OccurredAt: now, Payload: []byte(`{"body":"hi"}`),
		},
	}
	sm := messages.NewSystemMessage("trigger", "agent:"+targetAgent.Slug, "hi", messages.SystemCategoryTrigger)
	require.NoError(t, ApplyDispatchedEventEnvelope(sm, req))

	fault.Arm()
	inc, _, _ := attachDispatchedChatHistory(mctx, srv, targetAgent, MessageEventPayload{
		AgentID: targetAgent.ID, Message: "hi", History: &MessageHistorySpec{Messages: 5},
	}, req, sm)

	assert.Equal(t, 1, inc, "participant target agent must receive the 1 history message")
	require.GreaterOrEqual(t, getProjectCalls, 1, "non-vacuity: authorizeConversationReadChecked must call GetProject")
	require.Equal(t, 1, listMessagesCalls, "non-vacuity: attachDispatchedChatHistory must call ListMessages")
	assert.False(t, getProjectSawInputMemo, "authorizeConversationReadChecked must not observe caller AuthzInputMemo")
	assert.False(t, getProjectSawEdgesMemo, "authorizeConversationReadChecked must not observe caller DelegationEdgesMemo")
	assert.False(t, listMessagesSawInput, "ListMessages must not observe caller AuthzInputMemo")
	assert.False(t, listMessagesSawEdges, "ListMessages must not observe caller DelegationEdgesMemo")
}

type h1SpyMessageDispatcher struct {
	AgentDispatcher
	mu   sync.Mutex
	msgs []*messages.StructuredMessage
}

func (d *h1SpyMessageDispatcher) DispatchAgentMessage(ctx context.Context, agent *store.Agent, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	d.mu.Lock()
	d.msgs = append(d.msgs, structuredMsg)
	d.mu.Unlock()
	return d.AgentDispatcher.DispatchAgentMessage(ctx, agent, message, interrupt, structuredMsg)
}

func h1SetupChatOfflineStartFixture(t *testing.T, tag string, subjectMode string) (
	*triggerDispatchAgentFixture,
	*h1SpyMessageDispatcher,
	context.Context,
	*store.Conversation,
	TriggerResponse,
) {
	t.Helper()
	f := newTriggerDispatchAgentFixture(t, tag)
	ctx := context.Background()
	userCtx := f.userAuth(t, f.sched.creator)

	// Enable both hub.triggers and hub.chat_triggers.
	var active []experiments.Experiment
	for _, e := range f.sched.srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers || e.Name == experiments.ChatTriggers {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	f.sched.srv.experiments = reg

	spyDisp := &h1SpyMessageDispatcher{AgentDispatcher: f.sched.srv.GetDispatcher()}
	f.sched.srv.SetDispatcher(spyDisp)

	projID := f.sched.proj.ID
	conv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "group",
		Surface:     "native",
		DisplayName: "h1-m1-" + tag,
		ProjectID:   &projID,
	}
	require.NoError(t, f.sched.store.CreateConversation(ctx, conv))
	require.NoError(t, f.sched.store.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             api.NewUUID(),
		ConversationID: conv.ID,
		PrincipalKind:  "user",
		PrincipalID:    f.sched.creator.ID,
		Role:           "member",
		JoinedAt:       time.Now().UTC(),
	}))
	require.NoError(t, f.sched.store.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID:             api.NewUUID(),
		ProjectID:      projID,
		ConversationID: conv.ID,
		BoundBy:        f.sched.creator.ID,
		CreatedAt:      time.Now().UTC(),
	}))

	// Seed a stopped target agent so offline:start takes the creation path.
	now := time.Now().UTC()
	stoppedTarget := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "h1-m1-stopped-" + tag,
		Name:            "h1-m1-stopped-" + tag,
		ProjectID:       projID,
		Phase:           string(state.PhaseStopped),
		RuntimeBrokerID: f.sched.broker.ID,
		OwnerID:         f.sched.creator.ID,
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, f.sched.store.CreateAgent(ctx, stoppedTarget))

	var subjSpec *TriggerSubjectSpec
	if subjectMode != "" {
		subjSpec = &TriggerSubjectSpec{Mode: subjectMode}
	}
	rec := f.doJSON(t, userCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", projID),
		CreateTriggerRequest{
			Name:    "h1-m1-" + tag,
			Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindChat, ID: conv.ID},
			Match:   &TriggerMatchSpec{Types: []string{"chat.message.text"}},
			Subject: subjSpec,
			Action: TriggerActionSpec{
				Type:     store.TriggerActionMessage,
				AgentID:  stoppedTarget.ID,
				Message:  "Handle chat alert",
				Offline:  MessageOfflineStart,
				Template: "triage-worker",
				History:  &MessageHistorySpec{Messages: 10},
			},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tr TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
	require.Equal(t, MessageOfflineStart, tr.Action.Offline)
	require.NotNil(t, tr.Action.History)
	require.Equal(t, 10, tr.Action.History.Messages)

	return f, spyDisp, userCtx, conv, tr
}

// TestH1Oracle_OfflineStart_CreationPathZeroHistoryAndAudit pins M1/H1
// integration point 1 (arch §6.14 / sec10794 Info pin): an agent STARTED by
// message offline:start on a chat-source trigger with action.history configured
// receives 0 history and emits a content-free trigger.chat.history_denied audit
// with reason_class=not_participant.
func TestH1Oracle_OfflineStart_CreationPathZeroHistoryAndAudit(t *testing.T) {
	f, _, userCtx, conv, tr := h1SetupChatOfflineStartFixture(t, "create", "")
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	const priorCanary = "SECRET-PRIOR-MSG-CREATION-CANARY"
	require.NoError(t, f.sched.store.CreateMessage(ctx, &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.sched.proj.ID,
		ConversationID: conv.ID,
		Sender:         "user:" + f.sched.creator.DisplayName,
		SenderID:       f.sched.creator.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            priorCanary,
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		CreatedAt:      now.Add(-2 * time.Minute),
	}))

	f.sched.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      f.sched.proj.ID,
		ConversationID: conv.ID,
		MessageID:      api.NewUUID(),
		CreatedAt:      now,
		MessageType:    "chat",
		Body:           "triggering chat message",
		SenderKind:     "user",
		SenderID:       f.sched.creator.ID,
		SenderName:     f.sched.creator.DisplayName,
	})

	audits := h1CaptureSlogRecords(t, "trigger.chat.history_denied", func() {
		f.drainOneTriggerEvent(t)
	})

	f.client.mu.Lock()
	created := append([]*RemoteCreateAgentRequest(nil), f.client.calls...)
	f.client.mu.Unlock()
	require.Len(t, created, 1, "offline:start creation path must start one agent")
	createdAgentID := created[0].ID
	assert.NotContains(t, created[0].Config.Task, priorCanary,
		"newly started agent must not receive prior conversation history")

	histRec := f.doJSON(t, userCtx, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/triggers/%s/history", f.sched.proj.ID, tr.ID), nil)
	require.Equal(t, http.StatusOK, histRec.Code, histRec.Body.String())
	var hist ListTriggerFiresResponse
	require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &hist))
	require.Len(t, hist.Fires, 1)
	assert.Equal(t, store.TriggerFireStatusFired, hist.Fires[0].Status)
	assert.Equal(t, store.TriggerFireDeliveredViaDispatchAgent, hist.Fires[0].DeliveredVia)
	assert.Equal(t, 0, hist.Fires[0].HistoryIncluded)
	assert.Equal(t, 0, hist.Fires[0].HistoryBytes)
	assert.False(t, hist.Fires[0].HistoryTruncated)

	require.Len(t, audits, 1, "creation path must emit exactly one trigger.chat.history_denied audit")
	assert.Equal(t, chatHistoryDeniedNotParticipant, audits[0]["reason_class"])
	assert.Equal(t, conv.ID, audits[0]["conversation_id"])
	assert.Equal(t, createdAgentID, audits[0]["target_agent_id"])
	rawAudit, err := json.Marshal(audits[0])
	require.NoError(t, err)
	assert.NotContains(t, string(rawAudit), priorCanary, "history_denied audit must be content-free")
}

// TestH1Oracle_OfflineStart_ReusePathParticipantGate pins M1/H1 integration
// point 2 (arch §6.14): on the offline:start reuse path
// (fireOfflineStartReuseMessage -> core.Fire -> messageAction.Fire ->
// deliverMessageAction), H1's attachDispatchedChatHistory runs and the
// participant gate decides both outcomes:
//   - a non-participant started agent receives 0 history + not_participant audit;
//   - once added as a conversation participant, it receives bounded history.
func TestH1Oracle_OfflineStart_ReusePathParticipantGate(t *testing.T) {
	f, spyDisp, userCtx, conv, tr := h1SetupChatOfflineStartFixture(t, "reuse", store.TriggerSubjectModeReuse)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	const priorCanary = "PRIOR-HISTORY-REUSE-CANARY"
	require.NoError(t, f.sched.store.CreateMessage(ctx, &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.sched.proj.ID,
		ConversationID: conv.ID,
		Sender:         "user:" + f.sched.creator.DisplayName,
		SenderID:       f.sched.creator.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            priorCanary,
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		CreatedAt:      now.Add(-5 * time.Minute),
	}))

	// 1. First chat event starts the agent via offline:start (creation path).
	f.sched.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      f.sched.proj.ID,
		ConversationID: conv.ID,
		MessageID:      api.NewUUID(),
		CreatedAt:      now.Add(-2 * time.Minute),
		MessageType:    "chat",
		Body:           "first event starts agent",
		SenderKind:     "user",
		SenderID:       f.sched.creator.ID,
		SenderName:     f.sched.creator.DisplayName,
	})
	f.drainOneTriggerEvent(t)

	f.client.mu.Lock()
	require.Len(t, f.client.calls, 1)
	createdAgentID := f.client.calls[0].ID
	f.client.mu.Unlock()

	// Mark the started agent running so subsequent events reuse it via message delivery.
	require.NoError(t, f.sched.store.UpdateAgentStatus(ctx, createdAgentID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
		Restore:  true,
	}))

	// 2. Second chat event reuses the started agent while it is NOT a participant
	//    -> 0 history + trigger.chat.history_denied(not_participant).
	f.sched.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      f.sched.proj.ID,
		ConversationID: conv.ID,
		MessageID:      api.NewUUID(),
		CreatedAt:      now.Add(-1 * time.Minute),
		MessageType:    "chat",
		Body:           "second event reuse non-participant",
		SenderKind:     "user",
		SenderID:       f.sched.creator.ID,
		SenderName:     f.sched.creator.DisplayName,
	})
	nonPartAudits := h1CaptureSlogRecords(t, "trigger.chat.history_denied", func() {
		f.drainOneTriggerEvent(t)
	})

	spyDisp.mu.Lock()
	require.Len(t, spyDisp.msgs, 1, "non-participant reuse must deliver via message")
	nonPartMsg := spyDisp.msgs[0]
	spyDisp.mu.Unlock()
	assert.NotContains(t, string(nonPartMsg.Event), priorCanary,
		"non-participant reused agent must receive 0 history")
	require.Len(t, nonPartAudits, 1, "non-participant reuse must emit trigger.chat.history_denied")
	assert.Equal(t, chatHistoryDeniedNotParticipant, nonPartAudits[0]["reason_class"])
	assert.Equal(t, createdAgentID, nonPartAudits[0]["target_agent_id"])

	// 3. Add the started agent as a conversation participant and emit a third event
	//    -> reuse path delivers bounded history containing priorCanary.
	require.NoError(t, f.sched.store.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             api.NewUUID(),
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    createdAgentID,
		Role:           "member",
		JoinedAt:       now,
	}))

	f.sched.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      f.sched.proj.ID,
		ConversationID: conv.ID,
		MessageID:      api.NewUUID(),
		CreatedAt:      now,
		MessageType:    "chat",
		Body:           "third event reuse participant",
		SenderKind:     "user",
		SenderID:       f.sched.creator.ID,
		SenderName:     f.sched.creator.DisplayName,
	})
	partAudits := h1CaptureSlogRecords(t, "trigger.chat.history_denied", func() {
		f.drainOneTriggerEvent(t)
	})

	assert.Empty(t, partAudits, "participant reuse must not emit history_denied")
	spyDisp.mu.Lock()
	require.Len(t, spyDisp.msgs, 2, "participant reuse must deliver second message")
	partMsg := spyDisp.msgs[1]
	spyDisp.mu.Unlock()
	assert.Contains(t, string(partMsg.Event), priorCanary,
		"participant reused agent must receive bounded conversation history")

	// Confirm fire history rows record both outcomes cleanly.
	histRec := f.doJSON(t, userCtx, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/triggers/%s/history", f.sched.proj.ID, tr.ID), nil)
	require.Equal(t, http.StatusOK, histRec.Code, histRec.Body.String())
	var hist ListTriggerFiresResponse
	require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &hist))
	require.Len(t, hist.Fires, 3)

	var dispatchZero, msgZero, msgWithHist int
	for _, fire := range hist.Fires {
		assert.Equal(t, store.TriggerFireStatusFired, fire.Status)
		switch fire.DeliveredVia {
		case store.TriggerFireDeliveredViaDispatchAgent:
			if fire.HistoryIncluded == 0 && fire.HistoryBytes == 0 {
				dispatchZero++
			}
		case store.TriggerFireDeliveredViaMessage:
			if fire.HistoryIncluded == 0 && fire.HistoryBytes == 0 {
				msgZero++
			} else if fire.HistoryIncluded >= 1 && fire.HistoryBytes > 0 {
				msgWithHist++
			}
		}
	}
	assert.Equal(t, 1, dispatchZero, "creation fire must record delivered_via=dispatch_agent with 0 history")
	assert.Equal(t, 1, msgZero, "non-participant reuse fire must record delivered_via=message with 0 history")
	assert.Equal(t, 1, msgWithHist, "participant reuse fire must record delivered_via=message with history metrics")
}
