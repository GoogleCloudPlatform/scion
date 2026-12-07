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
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildSampleTriggerChatSnapshotWithThread creates a valid projected
// ScopeTriggerChat snapshot JSON byte slice with an optional thread_id.
func buildSampleTriggerChatSnapshotWithThread(t *testing.T, convID, threadID, projID, msgID, senderSlug, body string) []byte {
	t.Helper()
	facts, err := rulefacts.FromMessage(
		rulefacts.MessageInput{
			ID:         msgID,
			CreatedAt:  time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC),
			Type:       "chat",
			Sender:     "user:user-1",
			SenderID:   "user-1",
			Body:       body,
			BodySource: rulefacts.BodySourcePersisted,
			SenderEnd: &rulefacts.End{
				Kind:      rulefacts.EndKindUser,
				ID:        "user-1",
				Slug:      senderSlug,
				ProjectID: projID,
				Attributes: rulefacts.EndAttributes{
					Name: "Alice",
				},
			},
		},
		&rulefacts.ConversationInfo{
			Ref:                "conv:" + convID,
			ID:                 convID,
			Kind:               "group",
			Surface:            "native",
			ProjectID:          projID,
			ThreadID:           threadID,
			UserCount:          1,
			UserParticipantIDs: []string{"user-1"},
		},
		rulefacts.DeliveryInfo{
			Surface: "web_chat",
			Via:     "explicit",
		},
	)
	require.NoError(t, err)
	raw, err := rulefacts.MarshalTriggerChatSnapshot(facts, store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	return raw
}

// TestT1Oracle_ChatTriggerFiredCarriesReplyToFromSnapshot proves T1 (#10796):
//   - Chat trigger.fired carries reply_to: {conversation_id, thread_id (omitempty), message_id}
//     projected strictly from the stored trigger_events.facts snapshot (never re-derived
//     from a live store read — kills mutant 1).
//   - thread_id is omitted when empty and present when non-empty.
//   - The delivery framing line tells the agent it may reply through normal messaging and
//     that the hub never posts replies automatically.
func TestT1Oracle_ChatTriggerFiredCarriesReplyToFromSnapshot(t *testing.T) {
	t.Run("end-to-end live dispatch uses stored snapshot ids (thread absent, never live read)", func(t *testing.T) {
		srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
		ctx := context.Background()
		now := time.Now().UTC()

		targetAgent := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            "t1-target",
			Name:            "T1 Target",
			ProjectID:       projA.ID,
			Phase:           "running",
			Activity:        "idle",
			RuntimeBrokerID: "broker-t1",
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
			ExternalRef: "thread:" + projA.ID + ":t1-group",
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

		createTrPath := "/api/v1/projects/" + projA.ID + "/triggers"
		createTrResp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, createTrPath, map[string]any{
			"name": "t1-reply-to-chat",
			"source": map[string]any{
				"kind": "chat",
				"id":   conv.ID,
			},
			"match": map[string]any{
				"types":   []string{"chat.message.text"},
				"dialect": "cel",
				"expr":    `event.message.kind == "text" && event.actor.kind == "user"`,
			},
			"action": map[string]any{
				"type":    store.TriggerActionMessage,
				"agentId": targetAgent.ID,
				"message": "Chat trigger fired",
				"offline": "queue",
			},
		})
		require.Equal(t, http.StatusCreated, createTrResp.Code, createTrResp.Body.String())

		// Persist a real message row with originalMsgID so any live store read
		// would return originalMsgID / conv.ID instead of the mutated snapshot IDs.
		originalMsgID := uuid.NewString()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:             originalMsgID,
			ProjectID:      projA.ID,
			ConversationID: conv.ID,
			Sender:         "user:" + owner.ID,
			SenderID:       owner.ID,
			Recipient:      "conversation:" + conv.ID,
			RecipientID:    conv.ID,
			Msg:            "original row body",
			Type:           "chat",
			CreatedAt:      now,
		}))

		initialSnap := buildSampleTriggerChatSnapshotWithThread(t, conv.ID, "", projA.ID, originalMsgID, "alice", "original row body")
		evID := uuid.NewString()
		require.NoError(t, s.CreateTriggerEvent(ctx, &store.TriggerEvent{
			ID:         evID,
			ProjectID:  projA.ID,
			SourceKind: store.TriggerSourceKindChat,
			SourceID:   conv.ID,
			Type:       "chat.message.text",
			Subject:    "chat:" + conv.ID,
			DedupKey:   originalMsgID,
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: map[string]string{
				"kind":            "text",
				"type":            "chat",
				"origin":          "user",
				"conversation_id": conv.ID,
			},
			Payload:   `{"body":"original row body","attachments":0}`,
			Facts:     string(initialSnap),
			Origin:    "user",
			Status:    store.TriggerEventStatusPending,
			CreatedAt: now,
		}))

		// Mutate trigger_events.facts directly in DB so snapshot IDs diverge from
		// the messages table row and ev.SourceID / ev.DedupKey. This kills mutant 1
		// (building reply_to from a live read or from ev.SourceID/ev.DedupKey).
		snapConvID := "snap-conv-" + uuid.NewString()
		snapMsgID := "snap-msg-" + uuid.NewString()
		mutatedSnap := buildSampleTriggerChatSnapshotWithThread(t, snapConvID, "", projA.ID, snapMsgID, "alice", "mutated body")
		dbProvider, ok := s.(interface{ DB() *sql.DB })
		require.True(t, ok)
		_, err := dbProvider.DB().ExecContext(ctx, `UPDATE trigger_events SET facts = ? WHERE id = ?`, string(mutatedSnap), evID)
		require.NoError(t, err)

		disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
			Store:         s,
			Core:          serverTriggerCore{srv: srv},
			SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
			Rules:         srv.TriggerRules(),
		})
		require.NoError(t, err)
		evQueuePayload, err := json.Marshal(trigger.EventQueuePayload{
			Version: trigger.EventQueuePayloadVersion,
			EventID: evID,
		})
		require.NoError(t, err)
		handleRes := disp.HandleItem(ctx, durablequeue.Item{
			Seq:       1,
			Kind:      trigger.EventQueueKind,
			DedupKey:  evID,
			ProjectID: projA.ID,
			Payload:   evQueuePayload,
		}, nil)
		require.True(t, handleRes.Done, "live Dispatcher.HandleItem must succeed; err=%v", handleRes.Err)

		recDisp.mu.Lock()
		require.Len(t, recDisp.calls, 1)
		delivered := recDisp.calls[0].StructuredMessage
		recDisp.mu.Unlock()
		require.NotNil(t, delivered)

		rendered := delivered.DeliveryText
		// Framing line must mention reply_to and normal messaging (no hub auto-post).
		assert.Contains(t, rendered, "`reply_to`", "rendered chat trigger.fired delivery must include a reply_to framing line")

		envMap := extractDeliveryEnvelopeJSON(t, rendered)
		evObj, ok := envMap["event"].(map[string]any)
		require.True(t, ok)
		replyToRaw, hasReplyTo := evObj["reply_to"]
		require.True(t, hasReplyTo, "chat trigger.fired envelope must carry event.reply_to")
		replyToMap, ok := replyToRaw.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, snapConvID, replyToMap["conversation_id"], "reply_to.conversation_id must come from stored snapshot, not live read")
		assert.Equal(t, snapMsgID, replyToMap["message_id"], "reply_to.message_id must come from stored snapshot, not live read")
		assert.NotContains(t, replyToMap, "thread_id", "empty thread_id must be omitted from reply_to")
	})

	t.Run("thread_id present is projected into reply_to", func(t *testing.T) {
		ts := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
		convID := uuid.NewString()
		projID := uuid.NewString()
		msgID := uuid.NewString()
		threadID := "thread-42"

		snap := buildSampleTriggerChatSnapshotWithThread(t, convID, threadID, projID, msgID, "alice", "threaded message")
		body := buildDispatchedEventBody(&hubfire.FireEvent{
			ID:            "evt-thread-1",
			ProjectID:     projID,
			SourceKind:    store.TriggerSourceKindChat,
			SourceID:      convID,
			Type:          "chat.message.text",
			Subject:       "chat:" + convID,
			OccurredAt:    ts,
			ReceivedAt:    ts,
			Payload:       []byte(`{"body":"threaded message","attachments":0}`),
			FactsJSON:     snap,
			MaxFactsBytes: store.MaxTriggerEventFactsBytes,
			Trigger:       &hubfire.FireTriggerRef{ID: "tr-1", Name: "on-chat"},
		})

		raw, err := json.Marshal(body)
		require.NoError(t, err)
		var bodyMap map[string]any
		require.NoError(t, json.Unmarshal(raw, &bodyMap))

		replyToRaw, hasReplyTo := bodyMap["reply_to"]
		require.True(t, hasReplyTo, "EventBody must carry reply_to when thread_id is present")
		replyToMap, ok := replyToRaw.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, convID, replyToMap["conversation_id"])
		assert.Equal(t, threadID, replyToMap["thread_id"])
		assert.Equal(t, msgID, replyToMap["message_id"])
	})
}

// TestT1Oracle_SnapshotValidationFailureOmitsReplyToAndFacts proves that any
// snapshot validation failure (poisoned/undeclared key, oversize, malformed JSON)
// omits BOTH facts and reply_to (kills mutant 3).
func TestT1Oracle_SnapshotValidationFailureOmitsReplyToAndFacts(t *testing.T) {
	ts := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	convID := uuid.NewString()
	projID := uuid.NewString()
	msgID := uuid.NewString()

	cases := []struct {
		name      string
		factsJSON []byte
		maxBytes  int
	}{
		{
			name:      "poisoned snapshot with undeclared key",
			factsJSON: []byte(`{"message":{"id":"` + msgID + `","kind":"text","type":"chat","origin":"user","secret_internal":"leak","context":{"conversation":{"id":"` + convID + `","kind":"group","surface":"native"}}}}`),
			maxBytes:  store.MaxTriggerEventFactsBytes,
		},
		{
			name:      "oversize snapshot exceeding maxBytes",
			factsJSON: buildSampleTriggerChatSnapshotWithThread(t, convID, "thread-1", projID, msgID, "alice", "hello world"),
			maxBytes:  32, // smaller than serialized snapshot
		},
		{
			name:      "malformed JSON snapshot",
			factsJSON: []byte(`{"message":{"id":"` + msgID + `",`),
			maxBytes:  store.MaxTriggerEventFactsBytes,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sm := &messages.StructuredMessage{
				Version:     1,
				Timestamp:   ts.Format(time.RFC3339),
				Sender:      "trigger",
				SenderID:    "TRIGGER",
				Recipient:   "agent:builder",
				RecipientID: "agent-1",
				Msg:         "Chat trigger fired",
				Type:        messages.TypeSystem,
				Metadata:    map[string]string{"system_category": messages.SystemCategoryTrigger},
			}
			req := hubfire.FireRequest{
				ProjectID: projID,
				Authority: hubfire.RecordedAuthority{
					DefinitionKind: hubfire.DefinitionKindTrigger,
					DefinitionID:   "tr-1",
					FireID:         "fire-1",
				},
				Event: &hubfire.FireEvent{
					ID:            "evt-invalid-" + uuid.NewString(),
					ProjectID:     projID,
					SourceKind:    store.TriggerSourceKindChat,
					SourceID:      convID,
					Type:          "chat.message.text",
					Subject:       "chat:" + convID,
					OccurredAt:    ts,
					ReceivedAt:    ts,
					Payload:       []byte(`{"body":"hello","attachments":0}`),
					FactsJSON:     tc.factsJSON,
					MaxFactsBytes: tc.maxBytes,
					Trigger:       &hubfire.FireTriggerRef{ID: "tr-1", Name: "on-chat"},
				},
			}
			require.NoError(t, ApplyDispatchedEventEnvelope(sm, req))

			var evBody map[string]any
			require.NoError(t, json.Unmarshal(sm.Event, &evBody))
			assert.NotContains(t, evBody, "facts", "invalid snapshot must omit facts")
			assert.NotContains(t, evBody, "reply_to", "invalid snapshot must omit reply_to")

			mapped, addrs, err := messaging.EnvelopeFromStructured(sm, messaging.PersistedIdentity{MessageID: "msg-invalid-1"})
			require.NoError(t, err)
			rendered := messaging.FormatNewDelivery(mapped, addrs, nil, messaging.DeliveryOptions{}, false, false)
			assert.NotContains(t, rendered, `"reply_to"`, "rendered envelope must not contain reply_to on validation failure")
			assert.NotContains(t, rendered, "`reply_to`", "rendered envelope must not contain reply_to intro on validation failure")
		})
	}
}

// TestT1Oracle_NonChatSchedulerAndOtherEventKindsHaveNoReplyTo mirrors the
// R4-4 C2 pin for reply_to (kills mutant 2):
//   - Non-chat source kinds (webhook, github) carry no reply_to key.
//   - Schedule envelopes (DefinitionKindSchedule / schedule.fired) carry no reply_to
//     key and no reply_to intro, and EnvelopeFromStructured rejects smuggled reply_to
//     on scheduler senders.
//   - Non-trigger.fired event types carry no reply_to key even if chat+FactsJSON are set.
func TestT1Oracle_NonChatSchedulerAndOtherEventKindsHaveNoReplyTo(t *testing.T) {
	ts := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	validChatSnap := buildSampleTriggerChatSnapshotWithThread(t, "conv-1", "thread-1", "proj-1", "msg-1", "alice", "hello")

	t.Run("non-chat source kinds have no reply_to key", func(t *testing.T) {
		for _, sourceKind := range []string{store.TriggerSourceKindWebhook, store.TriggerSourceKindGitHub} {
			sm := &messages.StructuredMessage{
				Version:     1,
				Timestamp:   ts.Format(time.RFC3339),
				Sender:      "trigger",
				SenderID:    "TRIGGER",
				Recipient:   "agent:builder",
				RecipientID: "agent-1",
				Msg:         "Non-chat trigger fired",
				Type:        messages.TypeSystem,
				Metadata:    map[string]string{"system_category": messages.SystemCategoryTrigger},
			}
			req := hubfire.FireRequest{
				ProjectID: "proj-1",
				Authority: hubfire.RecordedAuthority{
					DefinitionKind: hubfire.DefinitionKindTrigger,
					DefinitionID:   "tr-nonchat",
					FireID:         "fire-nonchat",
				},
				Event: &hubfire.FireEvent{
					ID:            "evt-" + sourceKind,
					ProjectID:     "proj-1",
					SourceKind:    sourceKind,
					SourceID:      "src-1",
					Type:          sourceKind + ".event.created",
					Subject:       sourceKind + ":src-1",
					OccurredAt:    ts,
					ReceivedAt:    ts,
					Payload:       []byte(`{"ok":true}`),
					FactsJSON:     validChatSnap, // defensive probe: must be ignored for non-chat
					MaxFactsBytes: store.MaxTriggerEventFactsBytes,
					Trigger:       &hubfire.FireTriggerRef{ID: "tr-nonchat", Name: "on-nonchat"},
				},
			}
			require.NoError(t, ApplyDispatchedEventEnvelope(sm, req))
			assert.NotContains(t, string(sm.Event), `"reply_to"`, "source_kind=%s must carry no reply_to", sourceKind)

			mapped, addrs, err := messaging.EnvelopeFromStructured(sm, messaging.PersistedIdentity{MessageID: "msg-nc-1"})
			require.NoError(t, err)
			rendered := messaging.FormatNewDelivery(mapped, addrs, nil, messaging.DeliveryOptions{}, false, false)
			assert.NotContains(t, rendered, `"reply_to"`)
			assert.NotContains(t, rendered, "`reply_to`")
		}
	})

	t.Run("scheduled-message path (DefinitionKindSchedule) has no reply_to key", func(t *testing.T) {
		sm := &messages.StructuredMessage{
			Version:     1,
			Timestamp:   ts.Format(time.RFC3339),
			Sender:      "scheduler",
			SenderID:    "SCHEDULER",
			Recipient:   "agent:builder",
			RecipientID: "agent-1",
			Msg:         "Hourly tick",
			Type:        messages.TypeSystem,
			Metadata:    map[string]string{"system_category": messages.SystemCategoryScheduler},
		}
		req := hubfire.FireRequest{
			ProjectID: "proj-1",
			Authority: hubfire.RecordedAuthority{
				DefinitionKind: hubfire.DefinitionKindSchedule,
				DefinitionID:   "sched-1",
				FireID:         "fire-sched-1",
			},
			Event: &hubfire.FireEvent{
				ID:            "evt-sched-1",
				ProjectID:     "proj-1",
				SourceKind:    store.TriggerSourceKindChat, // defensive probe
				SourceID:      "sched-1",
				Type:          string(messaging.EventScheduleFired),
				Subject:       "schedule:sched-1",
				OccurredAt:    ts,
				ReceivedAt:    ts,
				FactsJSON:     validChatSnap,
				MaxFactsBytes: store.MaxTriggerEventFactsBytes,
				Schedule: &hubfire.FireScheduleRef{
					ID:      "sched-1",
					Name:    "hourly-sync",
					EventID: "evt-sched-1",
					FireAt:  ts,
				},
			},
		}
		require.NoError(t, ApplyDispatchedEventEnvelope(sm, req))
		assert.NotContains(t, string(sm.Event), `"reply_to"`, "schedule.fired must carry no reply_to")

		mapped, addrs, err := messaging.EnvelopeFromStructured(sm, messaging.PersistedIdentity{MessageID: "msg-sched-1"})
		require.NoError(t, err)
		rendered := messaging.FormatNewDelivery(mapped, addrs, nil, messaging.DeliveryOptions{}, false, false)
		assert.NotContains(t, rendered, `"reply_to"`)
		assert.NotContains(t, rendered, "`reply_to`")
	})

	t.Run("EnvelopeFromStructured rejects smuggled reply_to on scheduler sender", func(t *testing.T) {
		sm := &messages.StructuredMessage{
			Version:     1,
			Timestamp:   ts.Format(time.RFC3339),
			Sender:      "scheduler",
			SenderID:    "SCHEDULER",
			Recipient:   "agent:builder",
			RecipientID: "agent-1",
			Msg:         "Smuggled reply_to probe",
			Type:        messages.TypeSystem,
			Metadata:    map[string]string{"system_category": messages.SystemCategoryScheduler},
			Event:       []byte(`{"type":"schedule.fired","event_id":"evt-1","reply_to":{"conversation_id":"conv-1","message_id":"msg-1"}}`),
		}
		mapped, _, err := messaging.EnvelopeFromStructured(sm, messaging.PersistedIdentity{MessageID: "msg-sched-2"})
		require.NoError(t, err)
		require.NotNil(t, mapped.Event)
		assert.Equal(t, messaging.EventScheduleFired, mapped.Event.Type)
		assert.Empty(t, mapped.Event.EventID, "tainted scheduler EventBody with smuggled reply_to must be rejected wholesale")
		raw, err := json.Marshal(mapped.Event)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `"reply_to"`)
	})

	t.Run("non-trigger.fired event types carry no reply_to key", func(t *testing.T) {
		for _, evType := range []messaging.EventType{
			messaging.EventWebhookReceived,
			messaging.EventScheduleFired,
			messaging.EventAgentStateChanged,
			messaging.EventDeliveryFailed,
		} {
			body := buildDispatchedEventBody(&hubfire.FireEvent{
				ID:            "evt-" + string(evType),
				ProjectID:     "proj-1",
				SourceKind:    store.TriggerSourceKindChat,
				SourceID:      "conv-1",
				Type:          string(evType),
				Subject:       "sub-1",
				OccurredAt:    ts,
				ReceivedAt:    ts,
				FactsJSON:     validChatSnap,
				MaxFactsBytes: store.MaxTriggerEventFactsBytes,
			})
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), `"reply_to"`, "event type %s (!= trigger.fired) must carry no reply_to key", evType)
		}
	})
}

// TestT1Oracle_RoutedAndMentionCopyMessageIDPin is the T1 CHECKPOINT pin:
// It pins the invariant that reply_to.message_id always names a persisted
// message row inside reply_to.conversation_id (the originating primary for
// routed and same-conversation copies; the delivered copy for standalone
// mention copies), verified against BOTH the R4-2 golden files and live R4-2
// fixtures:
//   - Routed broker-inbound (single- and multi-recipient): reply_to.message_id
//     is the originating (primary) persisted message row's ID in the bound group
//     conversation (secondary fan-out copies have FanoutCopy=true and do not emit).
//   - Same-conversation fan-out mention copy: FanoutCopy=true skips emission, so
//     the single emitted event carries the originating (primary) message ID.
//   - Standalone mention copy (copyIntent=true, copyFanoutCopy=false delivered
//     into a bound group conversation): reply_to.message_id is the delivered
//     copy's persisted message row ID in that bound conversation (the only
//     message ID present in that conversation and in ev.FactsJSON).
func TestT1Oracle_RoutedAndMentionCopyMessageIDPin(t *testing.T) {
	ts := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)

	t.Run("R4-2 goldens project reply_to.message_id == facts.message.id", func(t *testing.T) {
		goldens := []string{
			"chat_trigger_r4_2_broker_inbound_routed_multi.golden.json",
			"chat_trigger_r4_2_broker_inbound_routed_single.golden.json",
			"chat_trigger_r4_2_mention_copy.golden.json",
		}
		for _, name := range goldens {
			t.Run(name, func(t *testing.T) {
				rawGolden, err := os.ReadFile(filepath.Join("testdata", name))
				require.NoError(t, err)
				// R4-2 goldens normalize created_at to the literal placeholder "<CREATED_AT>",
				// which must be restored to a valid RFC3339 timestamp for ScopeTriggerChat validation.
				hydrated := strings.ReplaceAll(string(rawGolden), `\u003cCREATED_AT\u003e`, "2026-12-06T01:00:00Z")
				hydrated = strings.ReplaceAll(hydrated, "<CREATED_AT>", "2026-12-06T01:00:00Z")
				var doc struct {
					SourceKind string          `json:"source_kind"`
					Type       string          `json:"type"`
					Facts      json.RawMessage `json:"facts"`
				}
				require.NoError(t, json.Unmarshal([]byte(hydrated), &doc))
				require.Equal(t, store.TriggerSourceKindChat, doc.SourceKind)

				body := buildDispatchedEventBody(&hubfire.FireEvent{
					ID:            "evt-golden-" + name,
					ProjectID:     "<PROJECT_ID>",
					SourceKind:    doc.SourceKind,
					SourceID:      "<CONV_ID>",
					Type:          doc.Type,
					Subject:       "chat:<CONV_ID>",
					OccurredAt:    ts,
					ReceivedAt:    ts,
					FactsJSON:     doc.Facts,
					MaxFactsBytes: store.MaxTriggerEventFactsBytes,
					Trigger:       &hubfire.FireTriggerRef{ID: "tr-golden", Name: "golden"},
				})
				rawBody, err := json.Marshal(body)
				require.NoError(t, err)
				var bodyMap map[string]any
				require.NoError(t, json.Unmarshal(rawBody, &bodyMap))

				replyToRaw, ok := bodyMap["reply_to"]
				require.True(t, ok, "golden %s must project reply_to", name)
				replyToMap, ok := replyToRaw.(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "<CONV_ID>", replyToMap["conversation_id"])
				assert.Equal(t, "<MSG_ID>", replyToMap["message_id"])
				assert.NotContains(t, replyToMap, "thread_id")
			})
		}
	})

	t.Run("live R4-2 routed multi-recipient pins originating primary message id", func(t *testing.T) {
		ctx := context.Background()
		env := newR42OracleEnv(t)
		now := ts.Format(time.RFC3339)

		boundConv := env.createBoundExternalGroup(t, "discord", "D0T1:1001")
		rec := env.postBroker(t, "/api/v1/broker/inbound/routed", "discord", routedInboundRequest{
			ProjectID:    env.project.ID,
			DefaultAgent: env.agent1.Slug,
			Surface:      "discord",
			ExternalRef:  "D0T1:1001",
			Message: &messages.StructuredMessage{
				Version:   messages.Version,
				Timestamp: now,
				Channel:   "discord",
				Sender:    "user:" + env.owner.Email,
				Msg:       "@alpha @beta routed multi T1 pin",
				Type:      messages.TypeInstruction,
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		evs := env.listChatEvents(t)
		require.Len(t, evs, 1, "routed multi-recipient emits 1 event")
		ev := evs[0]

		// Find the persisted primary and fan-out copy rows in the conversation.
		msgPage, err := env.store.ListMessages(ctx, store.MessageFilter{ConversationID: boundConv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		var primaryID string
		var copyIDs []string
		for _, m := range msgPage.Items {
			if m.FanoutCopy {
				copyIDs = append(copyIDs, m.ID)
			} else {
				primaryID = m.ID
			}
		}
		require.NotEmpty(t, primaryID, "must have a primary persisted message row")
		require.NotEmpty(t, copyIDs, "multi-recipient routed message must also persist secondary fan-out copy row")

		body := buildDispatchedEventBody(trigger.FireEventFromStored(&ev, &hubfire.FireTriggerRef{ID: "tr-1", Name: "on-chat"}))
		rawBody, err := json.Marshal(body)
		require.NoError(t, err)
		var bodyMap map[string]any
		require.NoError(t, json.Unmarshal(rawBody, &bodyMap))

		replyToMap, ok := bodyMap["reply_to"].(map[string]any)
		require.True(t, ok, "routed chat trigger.fired must carry reply_to")
		assert.Equal(t, boundConv.ID, replyToMap["conversation_id"])
		assert.Equal(t, primaryID, replyToMap["message_id"], "routed reply_to.message_id must equal the originating primary message ID")
		for _, cid := range copyIDs {
			assert.NotEqual(t, cid, replyToMap["message_id"], "routed reply_to.message_id must NOT be a secondary fan-out copy ID")
		}
	})

	t.Run("live R4-2 standalone mention copy pins delivered copy message id", func(t *testing.T) {
		ctx := context.Background()
		env := newR42OracleEnv(t)
		projID := env.project.ID

		copyConv := &store.Conversation{
			ID:          uuid.NewString(),
			Kind:        "group",
			Surface:     "native",
			ExternalRef: "thread:" + projID + ":t1-mention-copy",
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
			JoinedAt:       ts,
		}))
		env.bindGroupConversation(t, copyConv.ID)

		parentMsgID := uuid.NewString() // originating message from another conversation
		senderIdent := artifactTestAgent(env.agent1.ID, projID, ScopeAgentNotify)
		res, dmErr := env.srv.ExecuteAgentDM(ctx, &AgentDMInput{
			SenderAgent:         env.agent1,
			SenderIdentity:      senderIdent,
			TargetAgent:         env.agent2,
			Msg:                 "@beta standalone copy T1 pin",
			Type:                messages.TypeMention,
			Metadata:            map[string]string{"mention_source": copyConv.ExternalRef, "mention_position": "body"},
			ConversationID:      copyConv.ID,
			ConvResult:          &messaging.ConversationResult{ConversationID: copyConv.ID, Kind: "group", Surface: "native", ExternalRef: copyConv.ExternalRef},
			ProjectID:           projID,
			SkipPhaseGate:       true,
			copyIntent:          true,
			copyFanoutCopy:      false,
			copyParentMessageID: parentMsgID,
		})
		require.Nil(t, dmErr)
		require.NotNil(t, res)
		deliveredCopyID := res.MessageID
		require.NotEmpty(t, deliveredCopyID)
		require.NotEqual(t, parentMsgID, deliveredCopyID)

		evs := env.listChatEvents(t)
		require.Len(t, evs, 1)
		ev := evs[0]

		body := buildDispatchedEventBody(trigger.FireEventFromStored(&ev, &hubfire.FireTriggerRef{ID: "tr-copy", Name: "on-copy"}))
		rawBody, err := json.Marshal(body)
		require.NoError(t, err)
		var bodyMap map[string]any
		require.NoError(t, json.Unmarshal(rawBody, &bodyMap))

		replyToMap, ok := bodyMap["reply_to"].(map[string]any)
		require.True(t, ok, "standalone mention copy trigger.fired must carry reply_to")
		assert.Equal(t, copyConv.ID, replyToMap["conversation_id"])
		assert.Equal(t, deliveredCopyID, replyToMap["message_id"],
			"standalone mention copy reply_to.message_id must equal the delivered copy's persisted message ID in that bound conversation")
		assert.NotEqual(t, parentMsgID, replyToMap["message_id"])
	})
}

// TestT1Oracle_RetryAndRedriveParity proves that fire_retry and held-message
// redrive produce the exact same reply_to as initial dispatch.
func TestT1Oracle_RetryAndRedriveParity(t *testing.T) {
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC()

	convID := uuid.NewString()
	msgID := uuid.NewString()
	threadID := "thread-parity-1"
	snap := buildSampleTriggerChatSnapshotWithThread(t, convID, threadID, projA.ID, msgID, "alice-parity", "parity body")
	evID := uuid.NewString()
	storedEv := &store.TriggerEvent{
		ID:         evID,
		ProjectID:  projA.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   convID,
		Type:       "chat.message.text",
		Subject:    "chat:" + convID,
		DedupKey:   msgID,
		OccurredAt: now,
		ReceivedAt: now,
		Payload:    `{"body":"parity body","attachments":0}`,
		Facts:      string(snap),
		Origin:     "user",
		Status:     store.TriggerEventStatusProcessed,
		CreatedAt:  now,
	}
	require.NoError(t, s.CreateTriggerEvent(ctx, storedEv))

	tr := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projA.ID,
		Name:          "parity-chat-tr",
		SourceKind:    store.TriggerSourceKindChat,
		SourceID:      convID,
		MatchTypes:    []string{"chat.message.text"},
		MatchDialect:  "cel",
		MatchRule:     `event.message.kind == "text"`,
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"agent-1","message":"parity fire","offline":"queue"}`,
		Status:        store.TriggerStatusActive,
		CreatedBy:     owner.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			AuthorizationRevision: 1,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, s.CreateTrigger(ctx, tr))

	fire := &store.TriggerFire{
		ID:          uuid.NewString(),
		TriggerID:   tr.ID,
		EventID:     evID,
		ProjectID:   projA.ID,
		ActionIndex: 0,
		ActionType:  store.TriggerActionMessage,
		Subject:     "chat:" + convID,
		Status:      store.TriggerFireStatusWaiting,
		LeaseUntil:  now.Add(time.Minute),
		StartedAt:   now,
		CreatedAt:   now,
		InitiatorAttribution: store.InitiatorAttribution{
			AuthorizationRevision: 1,
		},
	}
	_, _, err := s.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)

	// Reference initial dispatch EventBody.
	initBody := buildDispatchedEventBody(trigger.FireEventFromStored(storedEv, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}))
	initBytes, err := json.Marshal(initBody)
	require.NoError(t, err)
	var initMap map[string]any
	require.NoError(t, json.Unmarshal(initBytes, &initMap))
	require.Contains(t, initMap, "reply_to", "initial dispatch must carry reply_to")
	wantReplyTo, err := json.Marshal(initMap["reply_to"])
	require.NoError(t, err)

	// 1. fire_retry path: HandleFireRetryItem rebuilds FireRequest -> ApplyDispatchedEventEnvelope.
	t.Run("fire_retry parity", func(t *testing.T) {
		var capturedReq hubfire.FireRequest
		retryCore := &t1CapturingCore{onFire: func(req hubfire.FireRequest) { capturedReq = req }}
		retryDisp, dErr := trigger.NewDispatcher(trigger.DispatcherConfig{
			Store:         s,
			Core:          retryCore,
			SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
			Rules:         srv.TriggerRules(),
		})
		require.NoError(t, dErr)

		retryPayload, mErr := json.Marshal(trigger.FireRetryQueuePayload{
			Version: trigger.FireRetryQueuePayloadVersion,
			FireID:  fire.ID,
		})
		require.NoError(t, mErr)
		res := retryDisp.HandleFireRetryItem(ctx, durablequeue.Item{
			Seq:       1,
			Kind:      trigger.FireRetryQueueKind,
			DedupKey:  fire.ID,
			ProjectID: projA.ID,
			Payload:   retryPayload,
		}, nil)
		require.True(t, res.Done, "HandleFireRetryItem must succeed; err=%v", res.Err)
		require.NotNil(t, capturedReq.Event, "HandleFireRetryItem must forward Event")

		sm := &messages.StructuredMessage{
			Version:     1,
			Timestamp:   now.Format(time.RFC3339),
			Sender:      "trigger",
			SenderID:    "TRIGGER",
			Recipient:   "agent:builder",
			RecipientID: "agent-1",
			Msg:         "parity fire",
			Type:        messages.TypeSystem,
		}
		require.NoError(t, ApplyDispatchedEventEnvelope(sm, capturedReq))
		var retryEvBody map[string]any
		require.NoError(t, json.Unmarshal(sm.Event, &retryEvBody))
		require.Contains(t, retryEvBody, "reply_to", "fire_retry rebuilt envelope must carry reply_to")
		gotReplyTo, mErr := json.Marshal(retryEvBody["reply_to"])
		require.NoError(t, mErr)
		assert.JSONEq(t, string(wantReplyTo), string(gotReplyTo), "fire_retry reply_to must match initial dispatch")
	})

	// 2. held-message redrive path: enrichHeldTriggerMessage rebuilds sm.Event.
	t.Run("held-message redrive parity", func(t *testing.T) {
		row := &store.Message{
			ID:            uuid.NewString(),
			ProjectID:     projA.ID,
			TriggerFireID: fire.ID,
		}
		sm := &messages.StructuredMessage{
			Version:     1,
			Timestamp:   now.Format(time.RFC3339),
			Sender:      "trigger",
			SenderID:    "TRIGGER",
			Recipient:   "agent:builder",
			RecipientID: "agent-1",
			Msg:         "parity fire",
			Type:        messages.TypeSystem,
		}
		failReason, rErr := srv.enrichHeldTriggerMessage(ctx, row, sm)
		require.NoError(t, rErr)
		assert.Empty(t, failReason)
		require.NotEmpty(t, sm.Event)

		var heldEvBody map[string]any
		require.NoError(t, json.Unmarshal(sm.Event, &heldEvBody))
		require.Contains(t, heldEvBody, "reply_to", "held-message redrive rebuilt envelope must carry reply_to")
		gotReplyTo, mErr := json.Marshal(heldEvBody["reply_to"])
		require.NoError(t, mErr)
		assert.JSONEq(t, string(wantReplyTo), string(gotReplyTo), "held-message redrive reply_to must match initial dispatch")
	})
}

type t1CapturingCore struct {
	onFire func(hubfire.FireRequest)
}

func (c *t1CapturingCore) Fire(_ context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
	if c.onFire != nil {
		c.onFire(req)
	}
	return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
}

func (c *t1CapturingCore) Experiment(_ string) bool {
	return true
}
