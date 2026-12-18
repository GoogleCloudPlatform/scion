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
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
)

func setReactActionExperiments(t *testing.T, srv *Server, triggers, chatTriggers, systemOne, chatReactions bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.Triggers:
			e.Default = triggers
		case experiments.ChatTriggers:
			e.Default = chatTriggers
		case experiments.SystemOne:
			e.Default = systemOne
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

func TestReactAction_StageAVerticalSliceEndToEnd(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s, projA, _, owner, _, projectAdmin := newChatTriggerOracleServer(t)
	setReactActionExperiments(t, srv, true, true, true, true)

	// Configure a stubbed System One provider whose verdict we control per message.
	const (
		apiKey       = "sk-react-slice-test-key"
		instanceName = "ts-react-slice"
	)
	var (
		verdictMu   sync.Mutex
		verdictMode = "yes" // "yes" | "no" | "uncertain"
		s1Calls     atomic.Int32
	)
	setVerdict := func(mode string) {
		verdictMu.Lock()
		verdictMode = mode
		verdictMu.Unlock()
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s1Calls.Add(1)
		assert.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
		verdictMu.Lock()
		mode := verdictMode
		verdictMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "yes":
			_, _ = w.Write([]byte(`{
			  "model": "jev-1.14.0",
			  "answers": {
			    "ack": {"type": "noul", "noul": 0.93}
			  },
			  "usage": {"input_tokens": 24, "output_tokens": 2}
			}`))
		case "no":
			_, _ = w.Write([]byte(`{
			  "model": "jev-1.14.0",
			  "answers": {
			    "ack": {"type": "noul", "noul": 0.06}
			  },
			  "usage": {"input_tokens": 24, "output_tokens": 2}
			}`))
		case "uncertain":
			// Non-200 / ambiguous classification fails closed (no match, no reaction).
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"uncertain"}`))
		}
	}))
	t.Cleanup(tlsSrv.Close)

	// Seed the System One instance + project binding + internal API key secret.
	instID := uuid.NewString()
	secretName := "systemone.instance." + instID
	srv.secretBackend = &stubSystemOneSecretBackend{
		getFn: func(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
			if name == secretName && scope == store.ScopeHub && scopeID == srv.hubID {
				return &secret.SecretWithValue{
					SecretMeta: secret.SecretMeta{SecretType: store.SecretTypeInternal},
					Value:      apiKey,
				}, nil
			}
			return nil, store.ErrNotFound
		},
	}
	srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithLoopbackServerForTesting(tlsSrv.URL, tlsSrv.Client()),
		),
	)
	require.NoError(t, s.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       instID,
		Name:     instanceName,
		Adapter:  "typesafe",
		Endpoint: tlsSrv.URL,
		Model:    "jev-1.14.0",
		Auth: store.SystemOneInstanceAuth{
			Kind:       store.SystemOneAuthKindAPIKey,
			SecretName: secretName,
		},
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
	}))
	_, _, err := s.AddProjectSystemOneInstance(ctx, projA.ID, instanceName)
	require.NoError(t, err)

	// Create a live addressee agent in projA.
	agentA := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "agent-ack",
		Name:            "Agent Ack",
		ProjectID:       projA.ID,
		Phase:           "running",
		Activity:        "idle",
		CreatedBy:       owner.ID,
		RuntimeBrokerID: "broker-react",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, s.CreateAgent(ctx, agentA))

	// Create a bound native group conversation with a live webchat topic.
	// CreateTopic dual-writes the conversation row with ExternalRef = thread:<projID>:<topicID>.
	topicID := uuid.NewString()
	require.NoError(t, srv.webChatStore.CreateTopic(ctx, webchat.WebChatTopic{
		ID:        topicID,
		ProjectID: projA.ID,
		Name:      "react-slice-topic",
		CreatedBy: owner.ID,
		CreatedAt: now,
	}))
	conv, err := s.GetConversationByExternalRef(ctx, "native", "thread:"+projA.ID+":"+topicID)
	require.NoError(t, err)
	require.NotNil(t, conv)
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		JoinedAt:       now,
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    agentA.ID,
		JoinedAt:       now,
	}))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		BoundBy:        projectAdmin.ID,
		CreatedAt:      now,
	}))

	// Author the chat trigger as project-admin with:
	//   1) CEL prefilter (user origin + resolved addressee)
	//   2) Binary system_one classifier bound to the project's instance
	//   3) react action with thumbs-up emoji
	s1Expr := fmt.Sprintf(`{
	  "inputs": ["event.message.body", "event.message.context.conversation.kind"],
	  "spec": {
	    "version": 1,
	    "binding": {"instance": %q},
	    "questions": [
	      {"id": "ack", "type": "binary", "instructions": "Does this message deserve an acknowledgement?"}
	    ],
	    "output": {"question": "ack"}
	  }
	}`, instanceName)

	createPath := "/api/v1/projects/" + projA.ID + "/triggers"
	createResp := doChatTriggerOracleReq(t, srv, projectAdmin, http.MethodPost, createPath, map[string]any{
		"name": "ack-react-slice",
		"source": map[string]any{
			"kind": store.TriggerSourceKindChat,
			"id":   conv.ID,
		},
		"match": map[string]any{
			"types": []string{"chat.message.text"},
			"rules": []map[string]any{
				{
					"dialect": "cel",
					"expr":    `event.attributes.origin == "user" && event.attributes.addressee_basis != "none"`,
				},
				{
					"dialect": "system_one",
					"expr":    s1Expr,
				},
			},
		},
		"action": map[string]any{
			"type":  store.TriggerActionReact,
			"emoji": "👍",
		},
	})
	require.Equal(t, http.StatusCreated, createResp.Code, createResp.Body.String())

	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createResp.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)
	assert.Equal(t, store.TriggerActionReact, created.Action.Type)
	assert.Equal(t, "👍", created.Action.Emoji)
	assert.Equal(t, "+1", created.Action.EmojiName)

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)

	dbProvider, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok)
	sqlDB := dbProvider.DB()

	dispatchLatestEvent := func(msgID string) *store.TriggerEvent {
		t.Helper()
		var evID string
		err := sqlDB.QueryRowContext(ctx,
			`SELECT id FROM trigger_events WHERE project_id = ? AND dedup_key = ?`,
			projA.ID, msgID,
		).Scan(&evID)
		require.NoError(t, err, "trigger_events row must exist for message %s", msgID)
		evPayload, err := json.Marshal(trigger.EventQueuePayload{
			Version: trigger.EventQueuePayloadVersion,
			EventID: evID,
		})
		require.NoError(t, err)
		res := disp.HandleItem(ctx, durablequeue.Item{
			Seq:       1,
			Kind:      trigger.EventQueueKind,
			DedupKey:  evID,
			ProjectID: projA.ID,
			Payload:   evPayload,
		}, nil)
		require.True(t, res.Done, "dispatcher HandleItem must succeed; err=%v", res.Err)
		ev, err := s.GetTriggerEvent(ctx, evID)
		require.NoError(t, err)
		return ev
	}

	// 1. User message mentioning agentA -> classifier says YES -> 👍 reaction by agentA with trigger provenance.
	setVerdict("yes")
	msg1ID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msg1ID,
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		Sender:         "user:" + owner.ID,
		SenderID:       owner.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            "@agent-ack please deploy the fix",
		Type:           "chat",
		Channel:        "web",
		CreatedAt:      now,
	}))
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projA.ID,
		ConversationID:  conv.ID,
		MessageID:       msg1ID,
		MessageType:     "chat",
		Body:            "@agent-ack please deploy the fix",
		CreatedAt:       now,
		SenderKind:      "user",
		SenderID:        owner.ID,
		SenderSlug:      "owner",
		SenderName:      owner.DisplayName,
		MentionAgentIDs: []string{agentA.ID},
	})
	ev1 := dispatchLatestEvent(msg1ID)
	assert.Equal(t, "mention", ev1.Attributes["addressee_basis"])
	assert.Equal(t, "1", ev1.Attributes["addressee_count"])
	_, hasLegacyAttr := ev1.Attributes["addressee_agent_id"]
	assert.False(t, hasLegacyAttr, "addressee_agent_id attribute must be dropped per Addendum C")
	assert.Equal(t, int32(1), s1Calls.Load())

	wantSource := "trigger:" + created.ID
	var (
		gotActorKind string
		gotActorID   string
		gotEmoji     string
		gotRowSource sql.NullString
	)
	require.NoError(t, sqlDB.QueryRowContext(ctx, `
SELECT actor_kind, actor_id, emoji, source
  FROM webchat_message_reaction
 WHERE message_id = ?`, msg1ID).Scan(&gotActorKind, &gotActorID, &gotEmoji, &gotRowSource))
	assert.Equal(t, "agent", gotActorKind)
	assert.Equal(t, agentA.ID, gotActorID)
	assert.Equal(t, "👍", gotEmoji)
	assert.True(t, gotRowSource.Valid)
	assert.Equal(t, wantSource, gotRowSource.String)

	// Verify reaction history row in webchat_reaction_event carries the same provenance.
	var (
		histCount   int
		histSource  sql.NullString
		histMsgID   string
	)
	require.NoError(t, sqlDB.QueryRowContext(ctx, `
SELECT COUNT(*), MIN(message_id), MIN(source)
  FROM webchat_reaction_event
 WHERE target_message_id = ?`, msg1ID).Scan(&histCount, &histMsgID, &histSource))
	assert.Equal(t, 1, histCount)
	assert.True(t, histSource.Valid)
	assert.Equal(t, wantSource, histSource.String)

	// Also verify ListReactionEvents surfaces Source.
	rs := webchat.MessageReactionStoreFrom(srv.webChatStore)
	require.NotNil(t, rs)
	evMap, err := rs.ListReactionEvents(ctx, []string{histMsgID})
	require.NoError(t, err)
	assert.Equal(t, wantSource, evMap[histMsgID].Source)

	// 2. Second fire (retry) -> idempotent no-op (Changed:false), no duplicate history or notice rows, rev unchanged.
	trRow, err := s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	reactPayload := trRow.ActionPayload
	if len(trRow.Actions) > 0 {
		reactPayload = trRow.Actions[0].Payload
	}
	fireEv := trigger.FireEventFromStored(ev1, &hubfire.FireTriggerRef{
		ID:   trRow.ID,
		Name: trRow.Name,
	})
	retryOut := srv.fireAction(ctx, hubfire.FireRequest{
		ProjectID: projA.ID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    trRow.InitiatorAttribution,
			Ceiling:        trRow.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   trRow.ID,
			FireID:         uuid.NewString(),
		},
		ActionType: store.TriggerActionReact,
		Payload:    reactPayload,
		Event:      fireEv,
		Attempts:   2,
	})
	assert.Equal(t, hubfire.FireStatusFired, retryOut.Status, "retry fire must succeed idempotently; err=%s", retryOut.Error)
	assert.Empty(t, retryOut.ResultRef, "no-op retry must not mint a new history message ID")

	var revAfterRetry int64
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT rev FROM webchat_message_reaction_rev WHERE message_id = ?`, msg1ID).Scan(&revAfterRetry))
	assert.Equal(t, int64(1), revAfterRetry, "rev must not bump on no-op retry")

	var histCountAfterRetry int
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_reaction_event WHERE target_message_id = ?`, msg1ID).Scan(&histCountAfterRetry))
	assert.Equal(t, 1, histCountAfterRetry, "no duplicate reaction history or notice rows on retry")

	// 3. Reaction's own chat.message.reaction event does not fire the rule (and ApplyReaction emitted no trigger_events).
	var totalTriggerEvents int
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trigger_events WHERE project_id = ?`, projA.ID).Scan(&totalTriggerEvents))
	assert.Equal(t, 1, totalTriggerEvents, "ApplyReaction must not emit a new trigger_events row")

	// Even if a synthetic chat.message.reaction event were sent directly to Fire, reactAction refuses it.
	reactionEv := *fireEv
	reactionEv.Type = "chat.message.reaction"
	reactionRefusal := srv.fireAction(ctx, hubfire.FireRequest{
		ProjectID: projA.ID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    trRow.InitiatorAttribution,
			Ceiling:        trRow.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   trRow.ID,
			FireID:         uuid.NewString(),
		},
		ActionType: store.TriggerActionReact,
		Payload:    reactPayload,
		Event:      &reactionEv,
		Attempts:   1,
	})
	assert.Equal(t, hubfire.FireStatusRefused, reactionRefusal.Status)
	assert.Equal(t, reactRefusalUnsupportedSource, reactionRefusal.Error)

	// 4. Classifier says NO -> no reaction written.
	setVerdict("no")
	msg2ID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msg2ID,
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		Sender:         "user:" + owner.ID,
		SenderID:       owner.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            "@agent-ack never mind",
		Type:           messages.TypeChat,
		Channel:        "web",
		CreatedAt:      now,
	}))
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projA.ID,
		ConversationID:  conv.ID,
		MessageID:       msg2ID,
		MessageType:     "chat",
		Body:            "@agent-ack never mind",
		CreatedAt:       now,
		SenderKind:      "user",
		SenderID:        owner.ID,
		SenderSlug:      "owner",
		SenderName:      owner.DisplayName,
		MentionAgentIDs: []string{agentA.ID},
	})
	_ = dispatchLatestEvent(msg2ID)
	var msg2Reactions int
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msg2ID).Scan(&msg2Reactions))
	assert.Equal(t, 0, msg2Reactions, "classifier NO must write zero reactions")

	// 5. Classifier says UNCERTAIN / fails -> fail closed, no reaction written.
	setVerdict("uncertain")
	msg3ID := uuid.NewString()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:             msg3ID,
		ProjectID:      projA.ID,
		ConversationID: conv.ID,
		Sender:         "user:" + owner.ID,
		SenderID:       owner.ID,
		Recipient:      "conversation:" + conv.ID,
		RecipientID:    conv.ID,
		Msg:            "@agent-ack ambiguous message",
		Type:           messages.TypeChat,
		Channel:        "web",
		CreatedAt:      now,
	}))
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projA.ID,
		ConversationID:  conv.ID,
		MessageID:       msg3ID,
		MessageType:     "chat",
		Body:            "@agent-ack ambiguous message",
		CreatedAt:       now,
		SenderKind:      "user",
		SenderID:        owner.ID,
		SenderSlug:      "owner",
		SenderName:      owner.DisplayName,
		MentionAgentIDs: []string{agentA.ID},
	})
	_ = dispatchLatestEvent(msg3ID)
	var msg3Reactions int
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msg3ID).Scan(&msg3Reactions))
	assert.Equal(t, 0, msg3Reactions, "classifier UNCERTAIN/failed must fail closed with zero reactions")
}
