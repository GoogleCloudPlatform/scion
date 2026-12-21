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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-jose/go-jose/v4/jwt"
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
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv.SetEventPublisher(pub)
	sseCh, unsubSSE := pub.Subscribe("project." + projA.ID + ".chat.message.reactions")
	defer unsubSSE()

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
	require.NoError(t, s.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{ProjectID: projA.ID, GroupEnabled: true, UpdatedBy: projectAdmin.ID}))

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
		histCount  int
		histSource sql.NullString
		histMsgID  string
	)
	require.NoError(t, sqlDB.QueryRowContext(ctx, `
SELECT COUNT(*), MIN(message_id), MIN(source)
  FROM webchat_reaction_event
 WHERE target_message_id = ?`, msg1ID).Scan(&histCount, &histMsgID, &histSource))
	assert.Equal(t, 1, histCount)
	assert.True(t, histSource.Valid)
	assert.Equal(t, wantSource, histSource.String)

	// Also verify ListReactionEvents, ListMessageReactions, GetMessageReactionDetail,
	// and the published SSE event all surface Source.
	rs := webchat.MessageReactionStoreFrom(srv.webChatStore)
	require.NotNil(t, rs)
	evMap, err := rs.ListReactionEvents(ctx, []string{histMsgID})
	require.NoError(t, err)
	assert.Equal(t, wantSource, evMap[histMsgID].Source)

	listed, err := rs.ListMessageReactions(ctx, []string{msg1ID}, "", "")
	require.NoError(t, err)
	require.Len(t, listed[msg1ID].Items, 1)
	require.Len(t, listed[msg1ID].Items[0].Actors, 1)
	assert.Equal(t, wantSource, listed[msg1ID].Items[0].Actors[0].Source)

	detail, err := rs.GetMessageReactionDetail(ctx, msg1ID, "", "")
	require.NoError(t, err)
	require.Len(t, detail.Items, 1)
	require.Len(t, detail.Items[0].Actors, 1)
	assert.Equal(t, wantSource, detail.Items[0].Actors[0].Source)

	select {
	case sseEv := <-sseCh:
		var ssePayload ChatMessageReactionsEvent
		require.NoError(t, json.Unmarshal(sseEv.Data, &ssePayload))
		assert.Equal(t, msg1ID, ssePayload.MessageID)
		require.NotNil(t, ssePayload.Actor)
		assert.Equal(t, wantSource, ssePayload.Actor.Source)
		require.Len(t, ssePayload.Reactions.Items, 1)
		require.Len(t, ssePayload.Reactions.Items[0].Actors, 1)
		assert.Equal(t, wantSource, ssePayload.Reactions.Items[0].Actors[0].Source)
	case <-time.After(time.Second):
		t.Fatal("expected live chat.message.reactions SSE event for trigger-placed reaction")
	}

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

// ---------------------------------------------------------------------------
// Stage B helpers
// ---------------------------------------------------------------------------

type reactTestFixture struct {
	srv          *Server
	s            store.Store
	sqlDB        *sql.DB
	projA        *store.Project
	projB        *store.Project
	owner        *store.User
	projectAdmin *store.User
	viewer       *store.User
	conv         *store.Conversation
	topicID      string
}

func newReactTestFixture(t *testing.T) *reactTestFixture {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s, projA, projB, owner, viewer, projectAdmin := newChatTriggerOracleServer(t)
	setReactActionExperiments(t, srv, true, true, true, true)

	topicID := uuid.NewString()
	require.NoError(t, srv.webChatStore.CreateTopic(ctx, webchat.WebChatTopic{
		ID:        topicID,
		ProjectID: projA.ID,
		Name:      "react-topic-" + topicID[:8],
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
	require.NoError(t, s.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{ProjectID: projA.ID, GroupEnabled: true, UpdatedBy: projectAdmin.ID}))

	dbProvider, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok)

	return &reactTestFixture{
		srv:          srv,
		s:            s,
		sqlDB:        dbProvider.DB(),
		projA:        projA,
		projB:        projB,
		owner:        owner,
		projectAdmin: projectAdmin,
		viewer:       viewer,
		conv:         conv,
		topicID:      topicID,
	}
}

func (f *reactTestFixture) addAgent(t *testing.T, projID, slug, phase string, msgMode string, joinConv bool) *store.Agent {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            slug,
		Name:            "Agent " + slug,
		ProjectID:       projID,
		Phase:           phase,
		Activity:        "idle",
		CreatedBy:       f.owner.ID,
		MessageMode:     msgMode,
		RuntimeBrokerID: "broker-react",
		Created:         now,
		Updated:         now,
	}
	require.NoError(t, f.s.CreateAgent(ctx, ag))
	if joinConv {
		require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
			ID:             uuid.NewString(),
			ConversationID: f.conv.ID,
			PrincipalKind:  "agent",
			PrincipalID:    ag.ID,
			JoinedAt:       now,
		}))
	}
	return ag
}

func (f *reactTestFixture) createReactTrigger(t *testing.T, caller Identity, name, emoji string, extraActions ...map[string]any) *store.Trigger {
	t.Helper()
	actions := []map[string]any{
		{"type": store.TriggerActionReact, "emoji": emoji},
	}
	actions = append(actions, extraActions...)
	body := map[string]any{
		"name": name,
		"source": map[string]any{
			"kind": store.TriggerSourceKindChat,
			"id":   f.conv.ID,
		},
		"match": map[string]any{
			"types":   []string{"chat.message.text"},
			"dialect": "cel",
			"expr":    `event.attributes.origin == "user" && event.attributes.addressee_basis != "none"`,
		},
		"actions": actions,
	}
	rec := doIdentReq(t, f.srv, caller, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", body)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var resp TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	tr, err := f.s.GetTrigger(context.Background(), resp.ID)
	require.NoError(t, err)
	return tr
}

func (f *reactTestFixture) postUserMessageAndEmit(t *testing.T, body string, mentionAgentIDs []string) (string, *store.TriggerEvent) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	msgID := uuid.NewString()
	require.NoError(t, f.s.CreateMessage(ctx, &store.Message{
		ID:             msgID,
		ProjectID:      f.projA.ID,
		ConversationID: f.conv.ID,
		Sender:         "user:" + f.owner.ID,
		SenderID:       f.owner.ID,
		Recipient:      "conversation:" + f.conv.ID,
		RecipientID:    f.conv.ID,
		Msg:            body,
		Type:           messages.TypeChat,
		Channel:        "web",
		CreatedAt:      now,
	}))
	f.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       f.projA.ID,
		ConversationID:  f.conv.ID,
		MessageID:       msgID,
		MessageType:     "chat",
		Body:            body,
		CreatedAt:       now,
		SenderKind:      "user",
		SenderID:        f.owner.ID,
		SenderSlug:      "owner",
		SenderName:      f.owner.DisplayName,
		MentionAgentIDs: mentionAgentIDs,
	})
	var evID string
	err := f.sqlDB.QueryRowContext(ctx,
		`SELECT id FROM trigger_events WHERE project_id = ? AND dedup_key = ?`,
		f.projA.ID, msgID,
	).Scan(&evID)
	require.NoError(t, err)
	ev, err := f.s.GetTriggerEvent(ctx, evID)
	require.NoError(t, err)
	return msgID, ev
}

func (f *reactTestFixture) dispatchEvent(t *testing.T, ev *store.TriggerEvent) {
	t.Helper()
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         f.s,
		Core:          serverTriggerCore{srv: f.srv},
		SubjectClaims: trigger.NewSubjectClaims(f.s, f.s, nil),
		Rules:         f.srv.TriggerRules(),
	})
	require.NoError(t, err)
	evPayload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)
	res := disp.HandleItem(context.Background(), durablequeue.Item{
		Seq:       1,
		Kind:      trigger.EventQueueKind,
		DedupKey:  ev.ID,
		ProjectID: f.projA.ID,
		Payload:   evPayload,
	}, nil)
	require.True(t, res.Done, "dispatcher HandleItem must succeed; err=%v", res.Err)
}

func doIdentReq(t *testing.T, srv *Server, ident Identity, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		switch v := body.(type) {
		case string:
			buf.WriteString(v)
		case []byte:
			buf.Write(v)
		default:
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	ctx := contextWithIdentity(req.Context(), ident)
	ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(ident))
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)
	return rr
}

func userIdent(u *store.User) UserIdentity {
	return NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "session")
}

func reactActionPayloadFromTrigger(tr *store.Trigger) string {
	if len(tr.Actions) > 0 {
		return tr.Actions[0].Payload
	}
	return tr.ActionPayload
}

func fireReactDirectly(srv *Server, tr *store.Trigger, ev *hubfire.FireEvent, attempts int) hubfire.FireOutcome {
	return srv.fireAction(context.Background(), hubfire.FireRequest{
		ProjectID: tr.ProjectID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    tr.InitiatorAttribution,
			Ceiling:        tr.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
			FireID:         uuid.NewString(),
		},
		ActionType: store.TriggerActionReact,
		Payload:    reactActionPayloadFromTrigger(tr),
		Event:      ev,
		Attempts:   attempts,
	})
}

// ---------------------------------------------------------------------------
// Scenario 1A (SEC-1.2): Strict payload allowlist & curated emoji validation
// ---------------------------------------------------------------------------

func TestReactAction_SEC1A_PayloadAllowlistAndEmojiValidation(t *testing.T) {
	f := newReactTestFixture(t)
	adminIdent := userIdent(f.projectAdmin)
	createPath := "/api/v1/projects/" + f.projA.ID + "/triggers"

	// 1. Disallowed cross-action / unknown fields via POST /triggers.
	badBodies := []struct {
		name string
		raw  string
	}{
		{"agentId", `{"name":"bad-agent","source":{"kind":"chat","id":"` + f.conv.ID + `"},"match":{"types":["chat.message.text"]},"action":{"type":"react","emoji":"👍","agentId":"` + uuid.NewString() + `"}}`},
		{"target", `{"name":"bad-target","source":{"kind":"chat","id":"` + f.conv.ID + `"},"match":{"types":["chat.message.text"]},"action":{"type":"react","emoji":"👍","target":"event"}}`},
		{"unknown_actor", `{"name":"bad-actor","source":{"kind":"chat","id":"` + f.conv.ID + `"},"match":{"types":["chat.message.text"]},"action":{"type":"react","emoji":"👍","actor":"agent:foo"}}`},
		{"unknown_messageId", `{"name":"bad-msgid","source":{"kind":"chat","id":"` + f.conv.ID + `"},"match":{"types":["chat.message.text"]},"action":{"type":"react","emoji":"👍","messageId":"m1"}}`},
		{"unknown_source", `{"name":"bad-src","source":{"kind":"chat","id":"` + f.conv.ID + `"},"match":{"types":["chat.message.text"]},"action":{"type":"react","emoji":"👍","source":"trigger:fake"}}`},
		{"disallowed_emoji", `{"name":"bad-emoji","source":{"kind":"chat","id":"` + f.conv.ID + `"},"match":{"types":["chat.message.text"]},"action":{"type":"react","emoji":"💩"}}`},
	}
	for _, tc := range badBodies {
		t.Run("POST_"+tc.name, func(t *testing.T) {
			rec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, createPath, tc.raw)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}

	// 2. PATCH /triggers with disallowed fields or invalid emoji is rejected.
	tr := f.createReactTrigger(t, adminIdent, "patch-check", "👍")
	patchPath := createPath + "/" + tr.ID
	for _, raw := range []string{
		`{"action":{"type":"react","emoji":"👍","agentId":"` + uuid.NewString() + `"}}`,
		`{"action":{"type":"react","emoji":"💩"}}`,
	} {
		rec := doIdentReq(t, f.srv, adminIdent, http.MethodPatch, patchPath, raw)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	}

	// 3. Direct ValidatePayload rejects unknown keys, mismatched emojiName, and non-allowlisted emojis.
	act := &reactAction{srv: f.srv}
	for _, badPayload := range []string{
		`{"emoji":"👍","agentId":"a1"}`,
		`{"emoji":"👍","actor":"a1"}`,
		`{"emoji":"👍","target":"m1"}`,
		`{"emoji":"👍","messageId":"m1"}`,
		`{"emoji":"👍","conversationId":"c1"}`,
		`{"emoji":"👍","source":"trigger:x"}`,
		`{"emoji":"👍","emojiName":"wrong"}`,
		`{"emoji":"💩"}`,
		`{"emoji":""}`,
		`{"emoji":"👍"} trailing`,
	} {
		assert.Error(t, act.ValidatePayload(hubfire.FireRequest{Payload: badPayload}), "payload=%s", badPayload)
	}

	// 4. Every emoji in webchat.AllowedReactionEmojis() validates by both glyph and shortcode.
	for _, e := range webchat.AllowedReactionEmojis() {
		normGlyph, err := act.Validate(context.Background(), adminIdent, f.projA.ID, fmt.Sprintf(`{"emoji":%q}`, e.Glyph))
		require.NoError(t, err, "glyph %q must validate", e.Glyph)
		normName, err := act.Validate(context.Background(), adminIdent, f.projA.ID, fmt.Sprintf(`{"emoji":%q}`, e.Name))
		require.NoError(t, err, "shortcode %q must validate", e.Name)
		assert.Equal(t, normGlyph, normName)
		require.NoError(t, act.ValidatePayload(hubfire.FireRequest{Payload: normGlyph}))
	}
}

// ---------------------------------------------------------------------------
// Scenarios 1D & 1E-a (SEC-1.1-a, SEC-1.3-a, SEC-1.4-a): Default agent & forged events
// ---------------------------------------------------------------------------

func TestReactAction_SEC1D_1E_DefaultAgentAndForgedEvents(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	adminIdent := userIdent(f.projectAdmin)

	defAgent := f.addAgent(t, f.projA.ID, "default-ag", "running", "", true)
	tr := f.createReactTrigger(t, adminIdent, "default-agent-trig", "👍")

	// Set conv.DefaultAgentID = defAgent.ID.
	_, err := f.sqlDB.ExecContext(ctx, `UPDATE conversations SET default_agent_id = ? WHERE id = ?`, defAgent.ID, f.conv.ID)
	require.NoError(t, err)

	// 1D(i): 0 mentions, default agent is active participant -> default_agent basis, reacts as default agent.
	msg1ID, ev1 := f.postUserMessageAndEmit(t, "anyone there?", nil)
	assert.Equal(t, "default_agent", ev1.Attributes["addressee_basis"])
	assert.Equal(t, "1", ev1.Attributes["addressee_count"])
	f.dispatchEvent(t, ev1)

	var actorID string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT actor_id FROM webchat_message_reaction WHERE message_id = ?`, msg1ID).Scan(&actorID))
	assert.Equal(t, defAgent.ID, actorID)

	// 1D(ii): Default agent departs (LeftAt != nil) -> basis == "none", refuses no_addressee, never falls back to admin.
	leftAt := time.Now().UTC()
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE conversation_participants SET left_at = ? WHERE conversation_id = ? AND principal_id = ?`, leftAt, f.conv.ID, defAgent.ID)
	require.NoError(t, err)

	msg2ID, ev2 := f.postUserMessageAndEmit(t, "still there?", nil)
	assert.Equal(t, "none", ev2.Attributes["addressee_basis"])
	assert.Equal(t, "0", ev2.Attributes["addressee_count"])

	fev2 := trigger.FireEventFromStored(ev2, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name})
	out2 := fireReactDirectly(f.srv, tr, fev2, 1)
	assert.Equal(t, hubfire.FireStatusRefused, out2.Status)
	assert.Equal(t, reactRefusalNoAddressee, out2.Error)
	var msg2Count int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msg2ID).Scan(&msg2Count))
	assert.Equal(t, 0, msg2Count)

	// 1E-a: Forged FireEvent with mismatched Attributes["addressee_basis"] / ["addressee_count"],
	// missing FactsJSON, or corrupt FactsJSON -> refuses no_addressee with zero writes.
	fevBase := trigger.FireEventFromStored(ev1, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name})
	for _, tc := range []struct {
		name   string
		mutate func(e *hubfire.FireEvent)
	}{
		{"mismatched_basis_attr", func(e *hubfire.FireEvent) { e.Attributes["addressee_basis"] = "mention" }},
		{"mismatched_count_attr", func(e *hubfire.FireEvent) { e.Attributes["addressee_count"] = "99" }},
		{"missing_facts", func(e *hubfire.FireEvent) { e.FactsJSON = nil }},
		{"corrupt_facts", func(e *hubfire.FireEvent) { e.FactsJSON = []byte(`{"not":"valid"}`) }},
	} {
		t.Run("forged_"+tc.name, func(t *testing.T) {
			cp := *fevBase
			cp.Attributes = make(map[string]string, len(fevBase.Attributes))
			for k, v := range fevBase.Attributes {
				cp.Attributes[k] = v
			}
			tc.mutate(&cp)
			out := fireReactDirectly(f.srv, tr, &cp, 1)
			assert.Equal(t, hubfire.FireStatusRefused, out.Status)
			assert.Equal(t, reactRefusalNoAddressee, out.Error)
		})
	}
}

// ---------------------------------------------------------------------------
// Scenarios 2A, 2B, 2C, 2D, 2E (SEC-2.1..2.4): Roles, agents, UAT, revocation, source
// ---------------------------------------------------------------------------

func TestReactAction_SEC2_AuthoringRoleMatrixUATRevocationAndSource(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	createPath := "/api/v1/projects/" + f.projA.ID + "/triggers"

	mkUserWithRole := func(email, sysRole, projRole string) *store.User {
		u := &store.User{
			ID:          uuid.NewString(),
			Email:       email,
			DisplayName: email,
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     now,
		}
		require.NoError(t, f.s.CreateUser(ctx, u))
		if sysRole != "" {
			rd, err := f.s.GetRoleDefinitionByName(ctx, sysRole, store.RoleScopeSystem)
			require.NoError(t, err)
			_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: rd.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      u.ID,
				ScopeType:        store.RoleScopeSystem,
				CreatedBy:        f.owner.ID,
				CreatedAt:        now,
			})
			require.NoError(t, err)
		}
		if projRole != "" {
			rd, err := f.s.GetRoleDefinitionByName(ctx, projRole, store.RoleScopeProject)
			require.NoError(t, err)
			_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: rd.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      u.ID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          f.projA.ID,
				CreatedBy:        f.owner.ID,
				CreatedAt:        now,
			})
			require.NoError(t, err)
		}
		return u
	}

	validReactBody := func(name string) map[string]any {
		return map[string]any{
			"name": name,
			"source": map[string]any{
				"kind": store.TriggerSourceKindChat,
				"id":   f.conv.ID,
			},
			"match": map[string]any{
				"types":   []string{"chat.message.text"},
				"dialect": "cel",
				"expr":    `event.attributes.origin == "user" && event.attributes.addressee_basis != "none"`,
			},
			"action": map[string]any{
				"type":  store.TriggerActionReact,
				"emoji": "👍",
			},
		}
	}

	// 2A: Role matrix.
	superAdminID := uuid.NewString()
	createTestUserWithRole(t, f.s, superAdminID, "sa@example.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	superAdmin, err := f.s.GetUser(ctx, superAdminID)
	require.NoError(t, err)
	hubAdmin := mkUserWithRole("ha@example.com", store.SystemRoleHubAdmin, "")
	member := mkUserWithRole("mem@example.com", "", store.ProjectRoleMember)
	visIssuer := "https://remote-hub.example.com"
	visEmail := "vis@example.com"
	visitor := &store.User{
		ID:             uuid.NewString(),
		DisplayName:    "vis@example.com",
		Role:           store.UserRoleViewer,
		Status:         store.UserStatusActive,
		Kind:           store.UserKindFederated,
		HomeIssuer:     &visIssuer,
		FederatedEmail: &visEmail,
		Created:        now,
	}
	require.NoError(t, f.s.CreateFederatedUser(ctx, visitor))
	visRD, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleVisitor, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: visRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      visitor.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projA.ID,
		CreatedBy:        f.owner.ID,
		CreatedAt:        now,
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		ident    Identity
		wantCode int
	}{
		{"project-owner", userIdent(f.owner), http.StatusCreated},
		{"project-admin", userIdent(f.projectAdmin), http.StatusCreated},
		{"hub-admin", userIdent(hubAdmin), http.StatusCreated},
		{"super-admin", userIdent(superAdmin), http.StatusCreated},
		{"project-member", userIdent(member), http.StatusForbidden},
		{"project-viewer", userIdent(f.viewer), http.StatusForbidden},
		{"project-visitor", userIdent(visitor), http.StatusForbidden},
	} {
		t.Run("role_"+tc.name, func(t *testing.T) {
			rec := doIdentReq(t, f.srv, tc.ident, http.MethodPost, createPath, validReactBody("role-"+tc.name))
			assert.Equal(t, tc.wantCode, rec.Code, rec.Body.String())
		})
	}

	// test_super_admin must be denied trigger.react_as_agent (TestAdminPolicyDeny).
	saRD, err := f.s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	testAdminIssuanceID := uuid.NewString()
	testAdminExp := now.Add(time.Hour)
	testSuperAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "test-sa@" + store.TestSuperAdminEmailDomain,
		DisplayName: "Test SA",
		Role:        store.TestAdminRole(store.UserKindTestSuperAdmin),
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestSuperAdmin,
		IssuedBy:    &f.owner.ID,
		IssuanceID:  &testAdminIssuanceID,
		ExpiresAt:   &testAdminExp,
		Created:     now,
	}
	_, err = f.s.CreateTestAdminUser(ctx, testSuperAdmin, saRD.ID)
	require.NoError(t, err)
	testSAIdent := NewAuthenticatedUser(testSuperAdmin.ID, testSuperAdmin.Email, testSuperAdmin.DisplayName, testSuperAdmin.Role, "api")
	recTestSA := doIdentReq(t, f.srv, testSAIdent, http.MethodPost, createPath, validReactBody("role-test-sa"))
	assert.Equal(t, http.StatusForbidden, recTestSA.Code, recTestSA.Body.String())

	// 2B: Agent authoring blocked (both with rule_proposals OFF and ON).
	ag := f.addAgent(t, f.projA.ID, "author-ag", "running", "", true)
	agIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ag.ID},
		ProjectID: f.projA.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate, "trigger:create", "trigger:update"},
		Ancestry:  []string{f.owner.ID},
	}}
	recAgOff := doIdentReq(t, f.srv, agIdent, http.MethodPost, createPath, validReactBody("agent-off"))
	assert.Equal(t, http.StatusForbidden, recAgOff.Code, recAgOff.Body.String())

	// Enable hub.rule_proposals and verify agent submission is STILL 403 Forbidden.
	var withProposals []experiments.Experiment
	for _, e := range f.srv.experimentRegistry().All() {
		if e.Name == experiments.RuleProposals {
			e.Default = true
		}
		withProposals = append(withProposals, e)
	}
	regProp, err := experiments.NewRegistry(withProposals, nil)
	require.NoError(t, err)
	origExp := f.srv.experiments
	f.srv.experiments = regProp
	recAgOn := doIdentReq(t, f.srv, agIdent, http.MethodPost, createPath, validReactBody("agent-on"))
	assert.Equal(t, http.StatusForbidden, recAgOn.Code, recAgOn.Body.String())
	f.srv.experiments = origExp

	// 2C: Scoped UAT enforcement (authoring + fire).
	mkUAT := func(u *store.User, projID string, scopes []string) (Identity, *store.UserAccessToken) {
		_, tok, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(u.ID), CreateTokenParams{
			UserID:   u.ID,
			Name:     "uat-" + uuid.NewString()[:8],
			Boundary: TokenBoundary{Kind: BoundaryKindProject, ProjectID: projID},
			Scopes:   scopes,
		})
		require.NoError(t, err)
		return NewScopedUserIdentityWithBoundary(
			userIdent(u),
			TokenBoundary{Kind: BoundaryKindProject, ProjectID: projID},
			tok.Scopes,
			tok.ID,
			tok.NormalizedCeiling(),
		), tok
	}
	uatMissingScope, _ := mkUAT(f.projectAdmin, f.projA.ID, []string{"trigger:create"})
	recUATNoScope := doIdentReq(t, f.srv, uatMissingScope, http.MethodPost, createPath, validReactBody("uat-no-scope"))
	assert.Equal(t, http.StatusForbidden, recUATNoScope.Code, recUATNoScope.Body.String())

	uatOtherProj, _ := mkUAT(f.owner, f.projB.ID, []string{"trigger:create", "trigger:react_as_agent"})
	recUATOtherProj := doIdentReq(t, f.srv, uatOtherProj, http.MethodPost, createPath, validReactBody("uat-other-proj"))
	assert.Equal(t, http.StatusForbidden, recUATOtherProj.Code, recUATOtherProj.Body.String())

	uatValid, uatValidRow := mkUAT(f.projectAdmin, f.projA.ID, []string{"trigger:create", "trigger:react_as_agent"})
	trUAT := f.createReactTrigger(t, uatValid, "uat-valid", "👍")

	// Revoke UAT before fire -> Fire refuses not_authorized.
	require.NoError(t, f.s.RevokeUserAccessToken(ctx, uatValidRow.ID))
	_, evUAT := f.postUserMessageAndEmit(t, "@author-ag uat check", []string{ag.ID})
	outUAT := fireReactDirectly(f.srv, trUAT, trigger.FireEventFromStored(evUAT, &hubfire.FireTriggerRef{ID: trUAT.ID, Name: trUAT.Name}), 1)
	assert.Equal(t, hubfire.FireStatusRefused, outUAT.Status)

	// 2D: Live demotion at fire: admin authors trigger, is demoted to project-member before fire -> refused not_authorized.
	demoteUser := mkUserWithRole("demote@example.com", "", store.ProjectRoleAdmin)
	trDemote := f.createReactTrigger(t, userIdent(demoteUser), "demote-trig", "👍")

	// Replace project-admin role binding with project-member.
	bindings, err := f.s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, demoteUser.ID)
	require.NoError(t, err)
	for _, b := range bindings {
		require.NoError(t, f.s.DeleteRoleBinding(ctx, b.ID))
	}
	memRD, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      demoteUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projA.ID,
		CreatedBy:        f.owner.ID,
		CreatedAt:        now,
	})
	require.NoError(t, err)

	msgDemoteID, evDemote := f.postUserMessageAndEmit(t, "@author-ag after demotion", []string{ag.ID})
	outDemote := fireReactDirectly(f.srv, trDemote, trigger.FireEventFromStored(evDemote, &hubfire.FireTriggerRef{ID: trDemote.ID, Name: trDemote.Name}), 1)
	assert.Equal(t, hubfire.FireStatusRefused, outDemote.Status)
	var demoteReactions int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgDemoteID).Scan(&demoteReactions))
	assert.Equal(t, 0, demoteReactions)

	// 2E: Source restriction at authoring (webhook / github / agent_lifecycle with react -> 400).
	epRec := doIdentReq(t, f.srv, userIdent(f.owner), http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/webhook-endpoints", map[string]any{
		"name": "wh-react-deny",
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var epResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &epResp))
	for _, tc := range []struct {
		name   string
		source map[string]any
		types  []string
	}{
		{"webhook", map[string]any{"kind": store.TriggerSourceKindWebhook, "id": epResp.ID}, []string{"webhook.received"}},
		{"agent_lifecycle", map[string]any{"kind": store.TriggerSourceKindAgentLifecycle, "id": ""}, []string{"agent.stopped"}},
	} {
		t.Run("non_chat_source_"+tc.name, func(t *testing.T) {
			rec := doIdentReq(t, f.srv, userIdent(f.owner), http.MethodPost, createPath, map[string]any{
				"name":   "bad-src-" + tc.name,
				"source": tc.source,
				"match":  map[string]any{"types": tc.types},
				"action": map[string]any{"type": store.TriggerActionReact, "emoji": "👍"},
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}
}

// ---------------------------------------------------------------------------
// Scenarios 3A-a, 3B-a, 3C, 3D, 3E, 3F, 3G-a (SEC-3.1..3.5-a) + EM item (a)
// ---------------------------------------------------------------------------

func TestReactAction_SEC3_LiveStandingMixedListAndGates(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	adminIdent := userIdent(f.projectAdmin)

	validA := f.addAgent(t, f.projA.ID, "valid-a", "running", "", true)
	departedB := f.addAgent(t, f.projA.ID, "departed-b", "running", "", true)
	heldC := f.addAgent(t, f.projA.ID, "held-c", "running", "", true)
	stoppedD := f.addAgent(t, f.projA.ID, "stopped-d", "stopped", "", true)
	noneModeE := f.addAgent(t, f.projA.ID, "none-mode-e", "running", store.MessageModeNone, true)
	crossProjF := f.addAgent(t, f.projB.ID, "cross-proj-f", "running", "", true)
	validG := f.addAgent(t, f.projA.ID, "valid-g", "running", "", true)
	siblingTarget := f.addAgent(t, f.projA.ID, "sibling-target", "running", "", false)

	// Place active hold on heldC.
	_, err := f.s.CreateAgentHolds(ctx, []*store.AgentHold{{
		AgentID: heldC.ID, ProjectID: f.projA.ID, Cause: store.AgentHoldCauseOwnerAccessEnded,
		RootPrincipalType: store.AgentHoldRootUser, RootPrincipalID: f.owner.ID,
		Trigger: store.MembershipLossTriggerMemberRemove, ActorKind: "system", ActorID: "hub", CorrelationID: "test",
	}})
	require.NoError(t, err)

	// Emit message mentioning all 7 agents BEFORE departedB leaves (so emit sees departedB active).
	tr := f.createReactTrigger(t, adminIdent, "mixed-list-trig", "👍")
	msgMixedID, evMixed := f.postUserMessageAndEmit(t, "hello mixed", []string{
		validA.ID, departedB.ID, heldC.ID, stoppedD.ID, noneModeE.ID, crossProjF.ID, validG.ID,
	})

	// Now depart departedB between emit and fire.
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE conversation_participants SET left_at = ? WHERE conversation_id = ? AND principal_id = ?`, time.Now().UTC(), f.conv.ID, departedB.ID)
	require.NoError(t, err)

	// 3A-a + EM item (a): Mixed list reacts for validA and validG only; out.Error contains ONLY allowlisted reason codes.
	outMixed := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(evMixed, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusFired, outMixed.Status)
	assert.Empty(t, outMixed.TargetAgentID, "SEC-8.3-a: multi-agent fire leaves TargetAgentID empty")

	knownReasons, _ := (&reactAction{srv: f.srv}).SanitizedReasons()
	require.NotEmpty(t, outMixed.Error, "mixed list with refused agents must record closed reason summary")
	gotTokens := strings.Split(outMixed.Error, ",")
	for _, tok := range gotTokens {
		assert.True(t, slices.Contains(knownReasons, tok), "unexpected non-allowlisted reason token %q in out.Error=%q", tok, outMixed.Error)
	}
	assert.Contains(t, gotTokens, reactRefusalAddresseeNotParticipant)
	assert.Contains(t, gotTokens, reactRefusalAddresseeInactive)
	assert.Contains(t, gotTokens, reactRefusalNotAuthorized)
	for _, forbidden := range []string{departedB.Slug, heldC.Slug, stoppedD.Slug, noneModeE.Slug, crossProjF.Slug, departedB.ID, heldC.ID} {
		assert.NotContains(t, outMixed.Error, forbidden)
	}

	rows, err := f.sqlDB.QueryContext(ctx, `SELECT actor_id FROM webchat_message_reaction WHERE message_id = ? ORDER BY actor_id`, msgMixedID)
	require.NoError(t, err)
	var reactedIDs []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		reactedIDs = append(reactedIDs, id)
	}
	_ = rows.Close()
	assert.ElementsMatch(t, []string{validA.ID, validG.ID}, reactedIDs)

	// 3B-a: All addressees invalid ([heldC, departedB]) -> refused, AND subsequent sibling message action still runs!
	recDisp := &recordingDispatcher{}
	f.srv.SetDispatcher(recDisp)
	trSibling := f.createReactTrigger(t, adminIdent, "refused-react-sibling-msg", "👍", map[string]any{
		"type":    store.TriggerActionMessage,
		"agentId": siblingTarget.ID,
		"message": "Sibling still ran",
		"offline": "queue",
	})
	// Re-add departedB briefly for emit, then depart again so evAllBad has [heldC, departedB].
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE conversation_participants SET left_at = NULL WHERE conversation_id = ? AND principal_id = ?`, f.conv.ID, departedB.ID)
	require.NoError(t, err)
	msgAllBadID, evAllBad := f.postUserMessageAndEmit(t, "all bad", []string{heldC.ID, departedB.ID})
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE conversation_participants SET left_at = ? WHERE conversation_id = ? AND principal_id = ?`, time.Now().UTC(), f.conv.ID, departedB.ID)
	require.NoError(t, err)

	// Pause tr so only trSibling runs on evAllBad.
	pauseRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers/"+tr.ID+"/pause", nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
	f.dispatchEvent(t, evAllBad)

	var allBadReactions int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgAllBadID).Scan(&allBadReactions))
	assert.Equal(t, 0, allBadReactions)
	recDisp.mu.Lock()
	assert.Len(t, recDisp.calls, 1, "sibling message action must still fire when react is refused")
	recDisp.mu.Unlock()
	_ = trSibling

	// 3G-a: Defensive dedupe & ordering on forged FactsJSON with duplicates [validA, validG, validA].
	msgDupID, evDup := f.postUserMessageAndEmit(t, "dup test", []string{validA.ID, validG.ID})
	fevDup := trigger.FireEventFromStored(evDup, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name})
	// Inject duplicate validA into FactsJSON and update addressee_count to match.
	var snapMap map[string]any
	require.NoError(t, json.Unmarshal(fevDup.FactsJSON, &snapMap))
	msgMap := snapMap["message"].(map[string]any)
	msgMap["addressee"] = map[string]any{
		"agent_ids": []string{validA.ID, validG.ID, validA.ID},
		"basis":     "mention",
	}
	fevDup.FactsJSON, err = json.Marshal(snapMap)
	require.NoError(t, err)
	dupAttrs := make(map[string]string, len(fevDup.Attributes))
	for k, v := range fevDup.Attributes {
		dupAttrs[k] = v
	}
	dupAttrs["addressee_count"] = "3"
	fevDup.Attributes = dupAttrs
	outDup := fireReactDirectly(f.srv, tr, fevDup, 1)
	assert.Equal(t, hubfire.FireStatusFired, outDup.Status)
	var dupReactCount int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgDupID).Scan(&dupReactCount))
	assert.Equal(t, 2, dupReactCount, "duplicates must be deduped to 2 reactions")

	// 3D: Experiment gates (web.chat_reactions off at authoring -> 404; off at fire -> reactions_disabled).
	setReactActionExperiments(t, f.srv, true, true, true, false)
	recOffCreate := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
		"name":   "reactions-off",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{"type": store.TriggerActionReact, "emoji": "👍"},
	})
	assert.Equal(t, http.StatusNotFound, recOffCreate.Code)

	outOffFire := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(evDup, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusRefused, outOffFire.Status)
	assert.Equal(t, reactRefusalReactionsDisabled, outOffFire.Error)

	// Re-enable reactions, disable chat_triggers -> refused reactions_disabled.
	setReactActionExperiments(t, f.srv, true, false, true, true)
	outChatOff := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(evDup, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusRefused, outChatOff.Status)
	assert.Equal(t, reactRefusalReactionsDisabled, outChatOff.Error)
	setReactActionExperiments(t, f.srv, true, true, true, true)

	// 3E: Non-native surface -> refused unsupported_surface.
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE conversations SET surface = 'slack' WHERE id = ?`, f.conv.ID)
	require.NoError(t, err)
	outSurf := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(evDup, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusRefused, outSurf.Status)
	assert.Equal(t, reactRefusalUnsupportedSurface, outSurf.Error)
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE conversations SET surface = 'native' WHERE id = ?`, f.conv.ID)
	require.NoError(t, err)

	// 3C: Conversation project mismatch -> refused not_authorized.
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE conversations SET project_id = ? WHERE id = ?`, f.projB.ID, f.conv.ID)
	require.NoError(t, err)
	outProj := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(evDup, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusRefused, outProj.Status)
	assert.Equal(t, reactRefusalNotAuthorized, outProj.Error)
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE conversations SET project_id = ? WHERE id = ?`, f.projA.ID, f.conv.ID)
	require.NoError(t, err)

	// 3F: Group source disabled between emit and fire -> refused unsupported_source.
	require.NoError(t, f.s.DeleteChatTriggerProjectSource(ctx, f.projA.ID))
	outUnbound := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(evDup, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusRefused, outUnbound.Status)
	assert.Equal(t, reactRefusalUnsupportedSource, outUnbound.Error)
}

// ---------------------------------------------------------------------------
// Scenarios 4B, 4C, 4D (SEC-4.1..4.4): Write-once provenance, HTTP anti-forgery, agent undo
// ---------------------------------------------------------------------------

func TestReactAction_SEC4_ProvenanceWriteOnceHTTPAndAgentUndo(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	adminIdent := userIdent(f.projectAdmin)
	ag := f.addAgent(t, f.projA.ID, "prov-ag", "running", "", true)
	tr := f.createReactTrigger(t, adminIdent, "prov-trig", "👍")

	agScopes, err := f.srv.authzService.CeilingFilteredAgentScopes(ctx, ag, f.srv.authzService.MintCandidateScopes(ag))
	require.NoError(t, err)
	agIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ag.ID},
		ProjectID: f.projA.ID,
		Scopes:    agScopes,
		Ancestry:  []string{f.owner.ID},
	}}

	// 4C + 4B(i): HTTP PUT with forged ?source=trigger:fake and JSON body {"source":"trigger:fake"}
	// writes source == "", and subsequent trigger fire is a no-op that preserves empty source.
	msg1ID, ev1 := f.postUserMessageAndEmit(t, "@prov-ag manual first", []string{ag.ID})
	reactURL1 := "/api/v1/conversations/" + f.conv.ID + "/messages/" + msg1ID + "/reactions/" + url.PathEscape("👍") + "?source=trigger:fake"
	putRec := doIdentReq(t, f.srv, agIdent, http.MethodPut, reactURL1, `{"source":"trigger:fake"}`)
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	var src1 sql.NullString
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT source FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`, msg1ID, ag.ID).Scan(&src1))
	assert.False(t, src1.Valid && src1.String != "", "HTTP API must never set trigger provenance")

	// Trigger fires 👍 on msg1ID -> no-op, source stays empty.
	out1 := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(ev1, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusFired, out1.Status)
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT source FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`, msg1ID, ag.ID).Scan(&src1))
	assert.False(t, src1.Valid && src1.String != "", "trigger fire must not overwrite manual reaction's empty provenance")

	// 4B(ii) + 4D: Trigger adds 👍 (source = trigger:<id>); agent PUT is no-op preserving provenance;
	// then agent DELETE removes it, with removal event having source == "" and original add event retaining trigger:<id>.
	msg2ID, ev2 := f.postUserMessageAndEmit(t, "@prov-ag trigger first", []string{ag.ID})
	out2 := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(ev2, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusFired, out2.Status)

	wantSrc := "trigger:" + tr.ID
	var src2 sql.NullString
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT source FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`, msg2ID, ag.ID).Scan(&src2))
	assert.True(t, src2.Valid && src2.String == wantSrc)

	reactURL2 := "/api/v1/conversations/" + f.conv.ID + "/messages/" + msg2ID + "/reactions/" + url.PathEscape("👍")
	putRec2 := doIdentReq(t, f.srv, agIdent, http.MethodPut, reactURL2, nil)
	require.Equal(t, http.StatusOK, putRec2.Code, putRec2.Body.String())
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT source FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`, msg2ID, ag.ID).Scan(&src2))
	assert.Equal(t, wantSrc, src2.String, "manual PUT must not strip trigger provenance")

	delRec := doIdentReq(t, f.srv, agIdent, http.MethodDelete, reactURL2, nil)
	require.Equal(t, http.StatusOK, delRec.Code, delRec.Body.String())

	var remaining int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`, msg2ID, ag.ID).Scan(&remaining))
	assert.Equal(t, 0, remaining, "agent DELETE must remove trigger-sourced reaction")

	var addSrc, remSrc sql.NullString
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT source FROM webchat_reaction_event WHERE target_message_id = ? AND op = 'add'`, msg2ID).Scan(&addSrc))
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT source FROM webchat_reaction_event WHERE target_message_id = ? AND op = 'remove'`, msg2ID).Scan(&remSrc))
	assert.Equal(t, wantSrc, addSrc.String)
	assert.False(t, remSrc.Valid && remSrc.String != "", "agent removal event must have empty source")
}

// ---------------------------------------------------------------------------
// Scenarios 5A (multi-agent) & 5B (SEC-5.1-a, SEC-5.2-a): Idempotency & flap throttle
// ---------------------------------------------------------------------------

func TestReactAction_SEC5_MultiAgentIdempotencyAndFlapThrottle(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	adminIdent := userIdent(f.projectAdmin)
	agA := f.addAgent(t, f.projA.ID, "idem-a", "running", "", true)
	agB := f.addAgent(t, f.projA.ID, "idem-b", "running", "", true)
	tr := f.createReactTrigger(t, adminIdent, "idem-trig", "👍")

	msgID, ev := f.postUserMessageAndEmit(t, "@idem-a @idem-b multi retry", []string{agA.ID, agB.ID})
	rs := webchat.MessageReactionStoreFrom(f.srv.webChatStore)
	require.NoError(t, rs.RecordMessageRecipients(ctx, msgID, []webchat.MessageRecipient{
		{MessageID: msgID, AgentID: agA.ID, Via: "mention"},
		{MessageID: msgID, AgentID: agB.ID, Via: "mention"},
	}))

	fev := trigger.FireEventFromStored(ev, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name})
	out1 := fireReactDirectly(f.srv, tr, fev, 1)
	assert.Equal(t, hubfire.FireStatusFired, out1.Status)

	var rev1, evCount1 int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT rev FROM webchat_message_reaction_rev WHERE message_id = ?`, msgID).Scan(&rev1))
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_reaction_event WHERE target_message_id = ?`, msgID).Scan(&evCount1))
	assert.Equal(t, 2, rev1)

	// 5A: Retry (Attempts: 2) is an idempotent no-op for both agents.
	out2 := fireReactDirectly(f.srv, tr, fev, 2)
	assert.Equal(t, hubfire.FireStatusFired, out2.Status)
	var rev2, evCount2 int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT rev FROM webchat_message_reaction_rev WHERE message_id = ?`, msgID).Scan(&rev2))
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_reaction_event WHERE target_message_id = ?`, msgID).Scan(&evCount2))
	assert.Equal(t, rev1, rev2)
	assert.Equal(t, evCount1, evCount2)

	// 5B: Flap throttle reuse — repeated add (trigger) / remove (agent DELETE) beyond
	// DefaultReactionFlapThrottleLimit (6) throttles further notices to agB.
	agAScopes, err := f.srv.authzService.CeilingFilteredAgentScopes(ctx, agA, f.srv.authzService.MintCandidateScopes(agA))
	require.NoError(t, err)
	agAIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: agA.ID},
		ProjectID: f.projA.ID,
		Scopes:    agAScopes,
		Ancestry:  []string{f.owner.ID},
	}}
	msgFlapID, evFlap := f.postUserMessageAndEmit(t, "@idem-a flap test", []string{agA.ID})
	require.NoError(t, rs.RecordMessageRecipients(ctx, msgFlapID, []webchat.MessageRecipient{
		{MessageID: msgFlapID, AgentID: agA.ID, Via: "mention"},
		{MessageID: msgFlapID, AgentID: agB.ID, Via: "mention"},
	}))
	fevFlap := trigger.FireEventFromStored(evFlap, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name})
	delURL := "/api/v1/conversations/" + f.conv.ID + "/messages/" + msgFlapID + "/reactions/" + url.PathEscape("👍")

	for i := 0; i < store.DefaultReactionFlapThrottleLimit+2; i++ {
		out := fireReactDirectly(f.srv, tr, fevFlap, 1)
		require.Equal(t, hubfire.FireStatusFired, out.Status)
		delRec := doIdentReq(t, f.srv, agAIdent, http.MethodDelete, delURL, nil)
		require.Equal(t, http.StatusOK, delRec.Code)
	}
	var noticeCount int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `
SELECT COUNT(*) FROM messages WHERE conversation_id = ? AND type = ? AND recipient_id = ?`,
		f.conv.ID, messages.TypeReactionNotice, agB.ID).Scan(&noticeCount))
	// Notice count for msgFlapID + earlier msgID: verify flap throttle capped notices for msgFlapID.
	var flapNotices int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `
SELECT COUNT(*) FROM webchat_reaction_event e
  JOIN messages m ON m.id = e.message_id
 WHERE e.target_message_id = ? AND m.type = ? AND m.recipient_id = ?`,
		msgFlapID, messages.TypeReactionNotice, agB.ID).Scan(&flapNotices))
	assert.Equal(t, store.DefaultReactionFlapThrottleLimit, flapNotices, "flap throttle must cap notices at DefaultReactionFlapThrottleLimit")
	_ = noticeCount
}

// ---------------------------------------------------------------------------
// Scenarios 6B, 6C, 6D, 6E-a, 6F-a (SEC-6.1..6.5-a): Loop guard, prefilter, rate limit, overflow, multi-mention
// ---------------------------------------------------------------------------

func TestReactAction_SEC6_LoopGuardPrefilterOverflowAndMultiMention(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	adminIdent := userIdent(f.projectAdmin)

	// Stubbed System One provider counting calls.
	const (
		apiKey       = "sk-sec6-test-key"
		instanceName = "ts-sec6"
	)
	var s1Calls atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s1Calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"ack":{"type":"noul","noul":0.94}},"usage":{"input_tokens":20,"output_tokens":2}}`))
	}))
	t.Cleanup(tlsSrv.Close)
	instID := uuid.NewString()
	secretName := "systemone.instance." + instID
	f.srv.secretBackend = &stubSystemOneSecretBackend{
		getFn: func(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
			if name == secretName && scope == store.ScopeHub && scopeID == f.srv.hubID {
				return &secret.SecretWithValue{SecretMeta: secret.SecretMeta{SecretType: store.SecretTypeInternal}, Value: apiKey}, nil
			}
			return nil, store.ErrNotFound
		},
	}
	f.srv.setSystemOneRuntimeOptions(systemoneruntime.WithEgressOptionsForTesting(egress.WithLoopbackServerForTesting(tlsSrv.URL, tlsSrv.Client())))
	require.NoError(t, f.s.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: instID, Name: instanceName, Adapter: "typesafe", Endpoint: tlsSrv.URL, Model: "jev-1.14.0",
		Auth:    store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: secretName},
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}))
	_, _, err := f.s.AddProjectSystemOneInstance(ctx, f.projA.ID, instanceName)
	require.NoError(t, err)

	s1Expr := fmt.Sprintf(`{"inputs":["event.message.body","event.message.context.conversation.kind"],"spec":{"version":1,"binding":{"instance":%q},"questions":[{"id":"ack","type":"binary","instructions":"Ack?"}],"output":{"question":"ack"}}}`, instanceName)
	createRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
		"name":   "sec6-s1-react",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
		"match": map[string]any{
			"types": []string{"chat.message.text"},
			"rules": []map[string]any{
				{"dialect": "cel", "expr": `event.attributes.origin == "user" && event.attributes.addressee_basis != "none"`},
				{"dialect": "system_one", "expr": s1Expr},
			},
		},
		"action": map[string]any{"type": store.TriggerActionReact, "emoji": "👍"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	tr, err := f.s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)

	// 6C: Prefilter short-circuits System One when 0 mentions and no default agent.
	_, evUnaddr := f.postUserMessageAndEmit(t, "unaddressed hello", nil)
	f.dispatchEvent(t, evUnaddr)
	assert.Equal(t, int32(0), s1Calls.Load(), "CEL prefilter must short-circuit System One for unaddressed messages")

	// 6F-a: Multi-mention positive acceptance (2 active agents A & B): 1 System One call, 2 reactions, 2 notices (A->B, B->A).
	agA := f.addAgent(t, f.projA.ID, "multi-a", "running", "", true)
	agB := f.addAgent(t, f.projA.ID, "multi-b", "running", "", true)
	msg2ID, ev2 := f.postUserMessageAndEmit(t, "@multi-a @multi-b please review", []string{agA.ID, agB.ID})
	rs := webchat.MessageReactionStoreFrom(f.srv.webChatStore)
	require.NoError(t, rs.RecordMessageRecipients(ctx, msg2ID, []webchat.MessageRecipient{
		{MessageID: msg2ID, AgentID: agA.ID, Via: "mention"},
		{MessageID: msg2ID, AgentID: agB.ID, Via: "mention"},
	}))
	f.dispatchEvent(t, ev2)
	assert.Equal(t, int32(1), s1Calls.Load(), "multi-mention must invoke System One strictly ONCE")

	var multiReactCount int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msg2ID).Scan(&multiReactCount))
	assert.Equal(t, 2, multiReactCount)

	var noticesForA, noticesForB int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_reaction_event e JOIN messages m ON m.id = e.message_id WHERE e.target_message_id = ? AND m.type = ? AND m.recipient_id = ? AND e.actor_id = ?`, msg2ID, messages.TypeReactionNotice, agA.ID, agB.ID).Scan(&noticesForA))
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_reaction_event e JOIN messages m ON m.id = e.message_id WHERE e.target_message_id = ? AND m.type = ? AND m.recipient_id = ? AND e.actor_id = ?`, msg2ID, messages.TypeReactionNotice, agB.ID, agA.ID).Scan(&noticesForB))
	assert.Equal(t, 1, noticesForA, "A must receive 1 notice for B's reaction")
	assert.Equal(t, 1, noticesForB, "B must receive 1 notice for A's reaction")

	// 6E-a: Overflow at MaxReactAddressees = 8 (9 active agents -> 1 System One call, first 8 react, 9th refused with addressee_limit_exceeded, status=fired).
	nineAgents := make([]*store.Agent, 9)
	nineIDs := make([]string, 9)
	for i := range nineAgents {
		nineAgents[i] = f.addAgent(t, f.projA.ID, fmt.Sprintf("ovf-%d", i), "running", "", true)
		nineIDs[i] = nineAgents[i].ID
	}
	s1CallsBeforeOvf := s1Calls.Load()
	msg9ID, ev9 := f.postUserMessageAndEmit(t, "nine mentions", nineIDs)
	f.dispatchEvent(t, ev9)
	assert.Equal(t, s1CallsBeforeOvf+1, s1Calls.Load(), "9 mentions must invoke System One strictly ONCE")

	var ovfReactCount int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msg9ID).Scan(&ovfReactCount))
	assert.Equal(t, MaxReactAddressees, ovfReactCount, "exactly MaxReactAddressees (8) agents must react")

	var ninthCount int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`, msg9ID, nineAgents[8].ID).Scan(&ninthCount))
	assert.Equal(t, 0, ninthCount, "9th mentioned agent must not react")

	var ovfFireStatus, ovfFireErr string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT status, error FROM trigger_fires WHERE event_id = ? AND action_type = 'react'`, ev9.ID).Scan(&ovfFireStatus, &ovfFireErr))
	assert.Equal(t, store.TriggerFireStatusFired, ovfFireStatus)
	assert.Equal(t, reactRefusalAddresseeLimitExceeded, ovfFireErr)

	// 6B: Defensive refusal on synthetic reaction / agent / bridge / non-chat events.
	fevBase := trigger.FireEventFromStored(ev2, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name})
	for _, tc := range []struct {
		name   string
		mutate func(e *hubfire.FireEvent)
	}{
		{"reaction_type", func(e *hubfire.FireEvent) { e.Type = "chat.message.reaction" }},
		{"agent_origin", func(e *hubfire.FireEvent) { e.Origin = "agent" }},
		{"bridge_origin", func(e *hubfire.FireEvent) { e.Origin = "bridge" }},
		{"non_chat_source", func(e *hubfire.FireEvent) { e.SourceKind = store.TriggerSourceKindWebhook }},
		{"stale_event", func(e *hubfire.FireEvent) {
			attrs := make(map[string]string, len(e.Attributes)+1)
			for k, v := range e.Attributes {
				attrs[k] = v
			}
			attrs["stale"] = "true"
			e.Attributes = attrs
		}},
		{"facts_reaction_type", func(e *hubfire.FireEvent) {
			var sm map[string]any
			require.NoError(t, json.Unmarshal(e.FactsJSON, &sm))
			sm["message"].(map[string]any)["type"] = messages.TypeReaction
			e.FactsJSON, _ = json.Marshal(sm)
		}},
	} {
		t.Run("defensive_"+tc.name, func(t *testing.T) {
			cp := *fevBase
			tc.mutate(&cp)
			out := fireReactDirectly(f.srv, tr, &cp, 1)
			assert.Equal(t, hubfire.FireStatusRefused, out.Status)
			assert.Equal(t, reactRefusalUnsupportedSource, out.Error)
		})
	}

	// 6D: Rate limit before classifier (exhaust chatTriggerLimiter burst of 60 -> excess events dropped before enqueue).
	s1CallsBeforeBurst := s1Calls.Load()
	var dropped int
	for i := 0; i < 80; i++ {
		mid := uuid.NewString()
		f.srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
			ProjectID: f.projA.ID, ConversationID: f.conv.ID, MessageID: mid,
			MessageType: "chat", Body: "burst", CreatedAt: now,
			SenderKind: "user", SenderID: f.owner.ID, SenderSlug: "owner", SenderName: f.owner.DisplayName,
			MentionAgentIDs: []string{agA.ID},
		})
		var exists int
		_ = f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trigger_events WHERE dedup_key = ?`, mid).Scan(&exists)
		if exists == 0 {
			dropped++
		}
	}
	assert.Greater(t, dropped, 0, "burst exceeding chatTriggerLimiter must drop excess events before enqueue")
	assert.Equal(t, s1CallsBeforeBurst, s1Calls.Load(), "rate-limited events must never invoke System One")
}

// ---------------------------------------------------------------------------
// Scenarios 7A, 7B, 8A, 8B (SEC-4.5, SEC-7.1..7.5, SEC-8.1..8.3-a) + EM item (b)
// ---------------------------------------------------------------------------

func TestReactAction_SEC7_8_ClassifierEgressAndPersistedTraces(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	adminIdent := userIdent(f.projectAdmin)
	ag := f.addAgent(t, f.projA.ID, "egress-ag-secret-name", "running", "", true)

	const (
		apiKey       = "sk-sec78-test-key"
		instanceName = "ts-sec78"
		canaryBody   = "CANARY_SECRET_BODY_991 please acknowledge"
	)
	var capturedBody []byte
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"ack":{"type":"noul","noul":0.91}},"usage":{"input_tokens":20,"output_tokens":2}}`))
	}))
	t.Cleanup(tlsSrv.Close)

	instID := uuid.NewString()
	secretName := "systemone.instance." + instID
	f.srv.secretBackend = &stubSystemOneSecretBackend{
		getFn: func(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
			if name == secretName && scope == store.ScopeHub && scopeID == f.srv.hubID {
				return &secret.SecretWithValue{SecretMeta: secret.SecretMeta{SecretType: store.SecretTypeInternal}, Value: apiKey}, nil
			}
			return nil, store.ErrNotFound
		},
	}
	f.srv.setSystemOneRuntimeOptions(systemoneruntime.WithEgressOptionsForTesting(egress.WithLoopbackServerForTesting(tlsSrv.URL, tlsSrv.Client())))
	require.NoError(t, f.s.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: instID, Name: instanceName, Adapter: "typesafe", Endpoint: tlsSrv.URL, Model: "jev-1.14.0",
		Auth:    store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: secretName},
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}))
	_, _, err := f.s.AddProjectSystemOneInstance(ctx, f.projA.ID, instanceName)
	require.NoError(t, err)

	// 7B: Missing / unbound project System One instance fails authoring validation.
	badS1Expr := `{"inputs":["event.message.body"],"spec":{"version":1,"binding":{"instance":"nonexistent-inst"},"questions":[{"id":"ack","type":"binary","instructions":"Ack?"}],"output":{"question":"ack"}}}`
	badRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
		"name":   "bad-s1-binding",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}, "rules": []map[string]any{{"dialect": "system_one", "expr": badS1Expr}}},
		"action": map[string]any{"type": store.TriggerActionReact, "emoji": "👍"},
	})
	assert.Equal(t, http.StatusBadRequest, badRec.Code, badRec.Body.String())

	// Create valid System One reaction trigger.
	s1Expr := fmt.Sprintf(`{"inputs":["event.message.body","event.message.context.conversation.kind"],"spec":{"version":1,"binding":{"instance":%q},"questions":[{"id":"ack","type":"binary","instructions":"Ack?"}],"output":{"question":"ack"}}}`, instanceName)
	createRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
		"name":   "sec78-trig",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
		"match": map[string]any{
			"types": []string{"chat.message.text"},
			"rules": []map[string]any{
				{"dialect": "cel", "expr": `event.attributes.origin == "user" && event.attributes.addressee_basis != "none"`},
				{"dialect": "system_one", "expr": s1Expr},
			},
		},
		"action": map[string]any{"type": store.TriggerActionReact, "emoji": "👍"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	msgID, ev := f.postUserMessageAndEmit(t, canaryBody, []string{ag.ID})
	f.dispatchEvent(t, ev)

	// 7A: Egress allowlist inspection — only declared fields, NO agent display names, NO user emails, NO secrets.
	reqStr := string(capturedBody)
	assert.Contains(t, reqStr, canaryBody)
	assert.NotContains(t, reqStr, f.owner.Email)
	assert.NotContains(t, reqStr, ag.Name)
	assert.NotContains(t, reqStr, ag.Slug)
	assert.NotContains(t, reqStr, apiKey)

	// 8A + EM item (b): trigger_fires.rule_trace carries answer/p_top only, NEVER canaryBody;
	// HistoryMsgBody carries the trigger provenance suffix ("<displayActor> reacted <glyph> (<emojiName>) via trigger <name>") and never contains canaryBody.
	var ruleTrace, fireErr, resultRef string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COALESCE(rule_trace, ''), COALESCE(error, ''), COALESCE(result_ref, '') FROM trigger_fires WHERE event_id = ? AND action_type = 'react'`, ev.ID).Scan(&ruleTrace, &fireErr, &resultRef))
	assert.Contains(t, ruleTrace, `"answer"`)
	assert.Contains(t, ruleTrace, `"p_top"`)
	assert.NotContains(t, ruleTrace, canaryBody)
	assert.NotContains(t, fireErr, canaryBody)
	assert.NotContains(t, resultRef, canaryBody)

	var histBody string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT msg FROM messages WHERE id = ?`, resultRef).Scan(&histBody))
	assert.Equal(t, fmt.Sprintf("%s reacted 👍 (+1) via trigger sec78-trig", ag.Name), histBody, "HistoryMsgBody must include trigger display name provenance suffix")
	assert.NotContains(t, histBody, canaryBody)

	// 8B: Store error sanitization — raw SQL/slug error from ApplyReaction is sanitized to "react failed".
	tr, err := f.s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	msgFaultID, evFault := f.postUserMessageAndEmit(t, "@egress-ag-secret-name fault check", []string{ag.ID})
	_, err = f.sqlDB.ExecContext(ctx, `CREATE TRIGGER fail_react_insert BEFORE INSERT ON webchat_message_reaction BEGIN SELECT RAISE(ABORT, 'sql: agent-secret-slug-999 failed'); END;`)
	require.NoError(t, err)
	faultOut := serverTriggerCore{srv: f.srv}.Fire(ctx, hubfire.FireRequest{
		ProjectID: f.projA.ID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    tr.InitiatorAttribution,
			Ceiling:        tr.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
			FireID:         uuid.NewString(),
		},
		ActionType: store.TriggerActionReact,
		Payload:    reactActionPayloadFromTrigger(tr),
		Event:      trigger.FireEventFromStored(evFault, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}),
		Attempts:   1,
	})
	_, err = f.sqlDB.ExecContext(ctx, `DROP TRIGGER fail_react_insert`)
	require.NoError(t, err)
	_ = msgFaultID
	assert.Equal(t, hubfire.FireStatusFailed, faultOut.Status)
	assert.Equal(t, reactFallbackError, faultOut.Error)
	assert.NotContains(t, faultOut.Error, "agent-secret-slug-999")
	_ = msgID
}

// ---------------------------------------------------------------------------
// Scenarios 9A, 9B, 9C (SEC-9.1-a, SEC-9.2-a, SEC-9.3-a): Notices & addressee identity isolation
// ---------------------------------------------------------------------------

func TestReactAction_SEC9_NoticesIdentityIsolationAndSelfExclusion(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	adminIdent := userIdent(f.projectAdmin)

	// agA has MessageMode = "owner" (can only message its owner, NOT sibling agB),
	// whereas authoring admin CAN message agB.
	agA := f.addAgent(t, f.projA.ID, "restricted-a", "running", store.MessageModeOwner, true)
	agB := f.addAgent(t, f.projA.ID, "target-b", "running", "", true)
	tr := f.createReactTrigger(t, adminIdent, "notice-policy-trig", "👍")

	msgID, ev := f.postUserMessageAndEmit(t, "@restricted-a check policy", []string{agA.ID})
	rs := webchat.MessageReactionStoreFrom(f.srv.webChatStore)
	require.NoError(t, rs.RecordMessageRecipients(ctx, msgID, []webchat.MessageRecipient{
		{MessageID: msgID, AgentID: agA.ID, Via: "mention"},
		{MessageID: msgID, AgentID: agB.ID, Via: "mention"},
	}))

	out := fireReactDirectly(f.srv, tr, trigger.FireEventFromStored(ev, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}), 1)
	assert.Equal(t, hubfire.FireStatusFired, out.Status)

	// 9A: Self-exclusion — agA receives 0 notices.
	var noticesA int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_reaction_event e JOIN messages m ON m.id = e.message_id WHERE e.target_message_id = ? AND m.type = ? AND m.recipient_id = ?`, msgID, messages.TypeReactionNotice, agA.ID).Scan(&noticesA))
	assert.Equal(t, 0, noticesA, "acting agent A must never receive a notice of its own reaction")

	// 9C: Agent messaging policy enforced — agA (owner mode) cannot message agB, so agB receives 0 notices
	// even though authoring admin CAN message agB (proves callerIdentity is agA, not admin).
	var noticesB int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_reaction_event e JOIN messages m ON m.id = e.message_id WHERE e.target_message_id = ? AND m.type = ? AND m.recipient_id = ?`, msgID, messages.TypeReactionNotice, agB.ID).Scan(&noticesB))
	assert.Equal(t, 0, noticesB, "notice authorization must use addressee agent identity, not authoring admin")
}

// ---------------------------------------------------------------------------
// Trigger render API round-trip for react action
// ---------------------------------------------------------------------------

func TestReactAction_RenderEndpoint(t *testing.T) {
	f := newReactTestFixture(t)
	adminIdent := userIdent(f.projectAdmin)
	ag := f.addAgent(t, f.projA.ID, "render-ag", "running", "", true)
	tr := f.createReactTrigger(t, adminIdent, "render-react-trig", "👍")
	_, ev := f.postUserMessageAndEmit(t, "@render-ag hello", []string{ag.ID})

	renderPath := "/api/v1/projects/" + f.projA.ID + "/triggers/" + tr.ID + "/render?eventId=" + ev.ID
	rec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, renderPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp TriggerRenderResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Empty(t, resp.Errors)
	require.NotNil(t, resp.Slots.Emoji)
	assert.Equal(t, "👍 (+1)", resp.Slots.Emoji.Rendered)
}

// ---------------------------------------------------------------------------
// Mixed partial-success store failure sanitization on Fired.Error
// ---------------------------------------------------------------------------

func TestReactAction_PartialStoreFailureSanitizesFiredError(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	adminIdent := userIdent(f.projectAdmin)

	agOK := f.addAgent(t, f.projA.ID, "partial-ok", "running", "", true)
	agFail := f.addAgent(t, f.projA.ID, "partial-fail-secret-slug", "running", "", true)
	tr := f.createReactTrigger(t, adminIdent, "partial-store-fail-trig", "👍")

	msgID, ev := f.postUserMessageAndEmit(t, "@partial-ok @partial-fail-secret-slug partial test", []string{agOK.ID, agFail.ID})

	// Fail ApplyReaction for agFail only, while agOK succeeds.
	triggerSQL := fmt.Sprintf(
		`CREATE TRIGGER fail_react_insert_partial BEFORE INSERT ON webchat_message_reaction WHEN NEW.actor_id = '%s' BEGIN SELECT RAISE(ABORT, 'sql: partial-fail-secret-slug-999 failed'); END;`,
		strings.ReplaceAll(agFail.ID, "'", "''"),
	)
	_, err := f.sqlDB.ExecContext(ctx, triggerSQL)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = f.sqlDB.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS fail_react_insert_partial`)
	})

	out := serverTriggerCore{srv: f.srv}.Fire(ctx, hubfire.FireRequest{
		ProjectID: f.projA.ID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    tr.InitiatorAttribution,
			Ceiling:        tr.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
			FireID:         uuid.NewString(),
		},
		ActionType: store.TriggerActionReact,
		Payload:    reactActionPayloadFromTrigger(tr),
		Event:      trigger.FireEventFromStored(ev, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}),
		Attempts:   1,
	})

	// One agent succeeded and one failed in ApplyReaction -> FireStatusFired with
	// Fired.Error containing only closed reason codes (never raw errors or agent IDs).
	assert.Equal(t, hubfire.FireStatusFired, out.Status)
	assert.Equal(t, reactFallbackError, out.Error)
	assert.NotContains(t, out.Error, agFail.ID)
	assert.NotContains(t, out.Error, agFail.Name)
	assert.NotContains(t, out.Error, "partial-fail-secret-slug-999")

	var okCount, failCount int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`, msgID, agOK.ID).Scan(&okCount))
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`, msgID, agFail.ID).Scan(&failCount))
	assert.Equal(t, 1, okCount)
	assert.Equal(t, 0, failCount)
}

// ---------------------------------------------------------------------------
// Phase 2a: by_answer payload validation, cross-action rejection, allowlist cap
// ---------------------------------------------------------------------------

func TestReactAction_Phase2a_ByAnswerPayloadValidation(t *testing.T) {
	f := newReactTestFixture(t)
	adminIdent := userIdent(f.projectAdmin)
	ctx := context.Background()

	// Security Delta Item 1: MaxReactByAnswerEntries matches curated allowlist size.
	assert.Equal(t, len(webchat.AllowedReactionEmojis()), MaxReactByAnswerEntries)
	assert.Equal(t, 12, MaxReactByAnswerEntries)

	// Direct ValidatePayload checks.
	action := &reactAction{srv: f.srv}
	require.NoError(t, action.ValidatePayload(hubfire.FireRequest{Payload: `{"by_answer":{"ack":"+1","agree":"heart"}}`}))
	require.NoError(t, action.ValidatePayload(hubfire.FireRequest{Payload: `{"emoji":"eyes","by_answer":{"ack":"👍"}}`}))
	require.NoError(t, action.ValidatePayload(hubfire.FireRequest{Payload: `{"emoji":"👍","by_answer":{}}`}))

	badPayloads := []struct {
		name string
		raw  string
	}{
		{"neither_emoji_nor_by_answer", `{}`},
		{"empty_by_answer_without_emoji", `{"by_answer":{}}`},
		{"unknown_json_field", `{"by_answer":{"ack":"👍"},"extra":true}`},
		{"non_allowlisted_emoji", `{"by_answer":{"ack":"🔥"}}`},
		{"colon_wrapped_shortcode", `{"by_answer":{"ack":":+1:"}}`},
		{"empty_emoji_value", `{"by_answer":{"ack":""}}`},
		{"uppercase_key", `{"by_answer":{"Ack":"👍"}}`},
		{"leading_hyphen_key", `{"by_answer":{"-ack":"👍"}}`},
		{"key_with_space", `{"by_answer":{"ack 1":"👍"}}`},
		{"key_too_long", fmt.Sprintf(`{"by_answer":{%q:"👍"}}`, strings.Repeat("a", 65))},
		{"too_many_entries", func() string {
			m := make(map[string]string, MaxReactByAnswerEntries+1)
			for i := 0; i <= MaxReactByAnswerEntries; i++ {
				m[fmt.Sprintf("k%d", i)] = "👍"
			}
			b, _ := json.Marshal(map[string]any{"by_answer": m})
			return string(b)
		}()},
	}
	for _, tc := range badPayloads {
		t.Run("validate_payload_"+tc.name, func(t *testing.T) {
			assert.Error(t, action.ValidatePayload(hubfire.FireRequest{Payload: tc.raw}))
		})
	}

	// Shortcode canonicalization persisted on POST /triggers.
	createRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
		"name":   "p2a-canon-react",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{
			"type":      store.TriggerActionReact,
			"emoji":     "eyes",
			"by_answer": map[string]string{"ack": "+1", "agree": "heart"},
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	tr, err := f.s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	var storedPayload reactActionPayload
	require.NoError(t, json.Unmarshal([]byte(reactActionPayloadFromTrigger(tr)), &storedPayload))
	assert.Equal(t, "👀", storedPayload.Emoji)
	assert.Equal(t, map[string]string{"ack": "👍", "agree": "❤️"}, storedPayload.ByAnswer)

	// Authoring-layer rejection: invalid keys, over-cap maps, and non-allowlisted emojis
	// must fail with 400 on both POST /triggers and PATCH /triggers/{id}.
	overCapByAnswer := make(map[string]string, MaxReactByAnswerEntries+1)
	for i := 0; i <= MaxReactByAnswerEntries; i++ {
		overCapByAnswer[fmt.Sprintf("k%d", i)] = "👍"
	}
	badAuthoringByAnswer := []struct {
		name     string
		byAnswer map[string]string
	}{
		{"bad_key", map[string]string{"Ack": "👍"}},
		{"over_cap", overCapByAnswer},
		{"non_allowlisted_emoji", map[string]string{"ack": "🔥"}},
	}
	for _, tc := range badAuthoringByAnswer {
		t.Run("authoring_post_"+tc.name, func(t *testing.T) {
			rec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
				"name":   "bad-authoring-" + tc.name,
				"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
				"match":  map[string]any{"types": []string{"chat.message.text"}},
				"action": map[string]any{
					"type":      store.TriggerActionReact,
					"by_answer": tc.byAnswer,
				},
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
		t.Run("authoring_patch_"+tc.name, func(t *testing.T) {
			rec := doIdentReq(t, f.srv, adminIdent, http.MethodPatch, "/api/v1/projects/"+f.projA.ID+"/triggers/"+created.ID, map[string]any{
				"action": map[string]any{
					"type":      store.TriggerActionReact,
					"by_answer": tc.byAnswer,
				},
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}

	// Cross-field rejection: by_answer rejected on message, dispatch_agent, github.comment
	// across POST /triggers and PATCH /triggers/{id}.
	ag := f.addAgent(t, f.projA.ID, "cross-field-ag", "running", "", true)
	nonReactActions := []struct {
		name   string
		action map[string]any
	}{
		{"message", map[string]any{"type": store.TriggerActionMessage, "agent": ag.ID, "message": "hi", "by_answer": map[string]string{"ack": "👍"}}},
		{"dispatch_agent", map[string]any{"type": store.TriggerActionDispatchAgent, "agent": ag.ID, "task": "hi", "by_answer": map[string]string{"ack": "👍"}}},
		{"github_comment", map[string]any{"type": store.TriggerActionGitHubComment, "body": "hi", "by_answer": map[string]string{"ack": "👍"}}},
	}
	for _, tc := range nonReactActions {
		t.Run("cross_field_post_"+tc.name, func(t *testing.T) {
			rec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
				"name":   "bad-cross-" + tc.name,
				"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
				"match":  map[string]any{"types": []string{"chat.message.text"}},
				"action": tc.action,
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
		t.Run("cross_field_patch_"+tc.name, func(t *testing.T) {
			rec := doIdentReq(t, f.srv, adminIdent, http.MethodPatch, "/api/v1/projects/"+f.projA.ID+"/triggers/"+created.ID, map[string]any{
				"action": tc.action,
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}
}

// ---------------------------------------------------------------------------
// Phase 2a: Match consumption, fallback matrix, retry guard, sanitized reasons
// ---------------------------------------------------------------------------

func TestReactAction_Phase2a_MatchConsumptionAndFallbackMatrix(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	adminIdent := userIdent(f.projectAdmin)
	ag := f.addAgent(t, f.projA.ID, "matrix-ag", "running", "", true)

	// Verify both new refusal reasons are in SanitizedReasons().
	reasons, _ := (&reactAction{srv: f.srv}).SanitizedReasons()
	assert.Contains(t, reasons, reactRefusalNoMatchAnswer)
	assert.Contains(t, reasons, reactRefusalUnmappedAnswer)

	// Create three triggers: (1) by_answer only, (2) by_answer + fallback emoji, (3) static emoji only.
	createTrig := func(name string, action map[string]any) *store.Trigger {
		rec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
			"name":   name,
			"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
			"match":  map[string]any{"types": []string{"chat.message.text"}},
			"action": action,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var resp TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		tr, err := f.s.GetTrigger(ctx, resp.ID)
		require.NoError(t, err)
		return tr
	}

	trMapOnly := createTrig("p2a-map-only", map[string]any{
		"type":      store.TriggerActionReact,
		"by_answer": map[string]string{"ack": "👍", "agree": "❤️"},
	})
	trMapFallback := createTrig("p2a-map-fallback", map[string]any{
		"type":      store.TriggerActionReact,
		"emoji":     "👀",
		"by_answer": map[string]string{"ack": "👍", "agree": "❤️"},
	})
	trStaticOnly := createTrig("p2a-static-only", map[string]any{
		"type":  store.TriggerActionReact,
		"emoji": "👍",
	})

	fireWith := func(tr *store.Trigger, match *hubfire.MatchProvenance, attempts int) (string, hubfire.FireOutcome) {
		msgID, ev := f.postUserMessageAndEmit(t, "@matrix-ag matrix case "+uuid.NewString(), []string{ag.ID})
		out := serverTriggerCore{srv: f.srv}.Fire(ctx, hubfire.FireRequest{
			ProjectID: f.projA.ID,
			Authority: hubfire.RecordedAuthority{
				Attribution:    tr.InitiatorAttribution,
				Ceiling:        tr.AuthorityCeiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   tr.ID,
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionReact,
			Payload:    reactActionPayloadFromTrigger(tr),
			Event:      trigger.FireEventFromStored(ev, &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name}),
			Match:      match,
			Attempts:   attempts,
		})
		return msgID, out
	}

	reactionGlyphs := func(msgID string) []string {
		rows, err := f.sqlDB.QueryContext(ctx, `SELECT emoji FROM webchat_message_reaction WHERE message_id = ?`, msgID)
		require.NoError(t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var g string
			require.NoError(t, rows.Scan(&g))
			out = append(out, g)
		}
		return out
	}

	t.Run("mapped_answer_wins_over_fallback", func(t *testing.T) {
		msgID, out := fireWith(trMapFallback, &hubfire.MatchProvenance{
			Dialect: "system_one", Class: "success", Answer: "agree",
		}, 1)
		assert.Equal(t, hubfire.FireStatusFired, out.Status)
		assert.Equal(t, []string{"❤️"}, reactionGlyphs(msgID))
	})

	t.Run("unmapped_answer_without_fallback_refuses_sanitized", func(t *testing.T) {
		const canaryAnswer = "CANARY_UNMAPPED_ANSWER_991"
		msgID, out := fireWith(trMapOnly, &hubfire.MatchProvenance{
			Dialect: "system_one", Class: "success", Answer: canaryAnswer,
		}, 1)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status)
		assert.Equal(t, reactRefusalUnmappedAnswer, out.Error)
		assert.NotContains(t, out.Error, canaryAnswer, "refusal reason must never interpolate Match.Answer")
		assert.Empty(t, reactionGlyphs(msgID))
	})

	t.Run("unmapped_answer_with_fallback_uses_fallback", func(t *testing.T) {
		msgID, out := fireWith(trMapFallback, &hubfire.MatchProvenance{
			Dialect: "system_one", Class: "success", Answer: "other",
		}, 1)
		assert.Equal(t, hubfire.FireStatusFired, out.Status)
		assert.Equal(t, []string{"👀"}, reactionGlyphs(msgID))
	})

	noAnswerCases := []struct {
		name  string
		match *hubfire.MatchProvenance
	}{
		{"nil_match", nil},
		{"wrong_dialect", &hubfire.MatchProvenance{Dialect: "cel", Class: "success", Answer: "ack"}},
		{"non_success_class", &hubfire.MatchProvenance{Dialect: "system_one", Class: "uncertain", Answer: "ack"}},
		{"empty_answer", &hubfire.MatchProvenance{Dialect: "system_one", Class: "success", Answer: ""}},
	}
	for _, tc := range noAnswerCases {
		t.Run("no_answer_without_fallback_"+tc.name, func(t *testing.T) {
			msgID, out := fireWith(trMapOnly, tc.match, 1)
			assert.Equal(t, hubfire.FireStatusRefused, out.Status)
			assert.Equal(t, reactRefusalNoMatchAnswer, out.Error)
			assert.Empty(t, reactionGlyphs(msgID))
		})
		t.Run("no_answer_with_fallback_first_attempt_"+tc.name, func(t *testing.T) {
			msgID, out := fireWith(trMapFallback, tc.match, 1)
			assert.Equal(t, hubfire.FireStatusFired, out.Status)
			assert.Equal(t, []string{"👀"}, reactionGlyphs(msgID))
		})
	}

	t.Run("retry_with_nil_match_refuses_even_when_fallback_emoji_set", func(t *testing.T) {
		msgID, out := fireWith(trMapFallback, nil, 2)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status)
		assert.Equal(t, reactRefusalNoMatchAnswer, out.Error)
		assert.Empty(t, reactionGlyphs(msgID))
	})

	t.Run("static_emoji_retry_with_nil_match_still_fires", func(t *testing.T) {
		msgID, out := fireWith(trStaticOnly, nil, 2)
		assert.Equal(t, hubfire.FireStatusFired, out.Status)
		assert.Equal(t, []string{"👍"}, reactionGlyphs(msgID))
	})
}

// ---------------------------------------------------------------------------
// Phase 2a: End-to-end chat.auto_react v2 preset, choice classification,
// abstain, unmapped, render round-trip, PATCH revision bump, and idempotency
// ---------------------------------------------------------------------------

func TestReactAction_Phase2a_EndToEndChoiceRuleAndIdempotency(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	adminIdent := userIdent(f.projectAdmin)
	ag := f.addAgent(t, f.projA.ID, "p2a-e2e-ag", "running", "", true)

	const (
		apiKey       = "sk-p2a-e2e-key"
		instanceName = "ts-p2a-e2e"
	)

	var (
		mu              sync.Mutex
		nextChoice      = "agree"
		nextProbs       = `{"ack":0.01,"agree":0.97,"humor":0.01,"none":0.01}`
		classifierCalls int32
	)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&classifierCalls, 1)
		mu.Lock()
		ans := nextChoice
		probs := nextProbs
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		resp := fmt.Sprintf(
			`{"model":"jev-1.14.0","answers":{"reaction_kind":{"type":"choice","choice":%q,"confidence":0.97,"probabilities":%s}},"usage":{"input_tokens":20,"output_tokens":2}}`,
			ans, probs,
		)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(tlsSrv.Close)

	instID := uuid.NewString()
	secretName := "systemone.instance." + instID
	f.srv.secretBackend = &stubSystemOneSecretBackend{
		getFn: func(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
			if name == secretName && scope == store.ScopeHub && scopeID == f.srv.hubID {
				return &secret.SecretWithValue{SecretMeta: secret.SecretMeta{SecretType: store.SecretTypeInternal}, Value: apiKey}, nil
			}
			return nil, store.ErrNotFound
		},
	}
	f.srv.setSystemOneRuntimeOptions(systemoneruntime.WithEgressOptionsForTesting(egress.WithLoopbackServerForTesting(tlsSrv.URL, tlsSrv.Client())))
	require.NoError(t, f.s.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: instID, Name: instanceName, Adapter: "typesafe", Endpoint: tlsSrv.URL, Model: "jev-1.14.0",
		Auth:    store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: secretName},
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}))
	_, _, err := f.s.AddProjectSystemOneInstance(ctx, f.projA.ID, instanceName)
	require.NoError(t, err)

	// 1. Compile chat.auto_react v2 preset over HTTP.
	compileRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "chat.auto_react",
		"fields": map[string]any{
			"instance":  instanceName,
			"reactions": "core",
		},
	})
	require.Equal(t, http.StatusOK, compileRec.Code, compileRec.Body.String())
	var compiled struct {
		Match struct {
			Types []string `json:"types"`
			Rules []struct {
				Dialect string `json:"dialect"`
				Expr    string `json:"expr"`
			} `json:"rules"`
		} `json:"match"`
		Form struct {
			Preset  string         `json:"preset"`
			Version int            `json:"version"`
			Fields  map[string]any `json:"fields"`
		} `json:"form"`
		SuggestedAction struct {
			Type     string            `json:"type"`
			ByAnswer map[string]string `json:"by_answer"`
		} `json:"suggested_action"`
	}
	require.NoError(t, json.Unmarshal(compileRec.Body.Bytes(), &compiled))
	require.Equal(t, "chat.auto_react", compiled.Form.Preset)
	require.Equal(t, 2, compiled.Form.Version)
	require.Len(t, compiled.Match.Rules, 2)
	require.Equal(t, "react", compiled.SuggestedAction.Type)
	require.Equal(t, map[string]string{"ack": "👍", "agree": "❤️", "humor": "😄"}, compiled.SuggestedAction.ByAnswer)

	// 2. Create trigger from compiled preset output (fail-closed: no fallback emoji).
	createRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
		"name":   "p2a-auto-react-e2e",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
		"match": map[string]any{
			"types": compiled.Match.Types,
			"rules": compiled.Match.Rules,
			"form":  compiled.Form,
		},
		"action": map[string]any{
			"type":      compiled.SuggestedAction.Type,
			"by_answer": compiled.SuggestedAction.ByAnswer,
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// 3. Render endpoint round-trip for by_answer.
	msgAgreeID, evAgree := f.postUserMessageAndEmit(t, "@p2a-e2e-ag thanks, worked great!", []string{ag.ID})
	renderRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost,
		"/api/v1/projects/"+f.projA.ID+"/triggers/"+created.ID+"/render?eventId="+evAgree.ID, nil)
	require.Equal(t, http.StatusOK, renderRec.Code, renderRec.Body.String())
	var renderResp TriggerRenderResponse
	require.NoError(t, json.Unmarshal(renderRec.Body.Bytes(), &renderResp))
	assert.Empty(t, renderResp.Errors)
	require.NotNil(t, renderResp.Slots.Emoji)
	assert.Equal(t, "ack=👍, agree=❤️, humor=😄", renderResp.Slots.Emoji.Rendered)

	// 4. Dispatch choice "agree" -> ❤️ with provenance source "trigger:<id>", 1 classifier call.
	atomic.StoreInt32(&classifierCalls, 0)
	f.dispatchEvent(t, evAgree)
	assert.Equal(t, int32(1), atomic.LoadInt32(&classifierCalls))

	var gotEmoji, gotSource string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx,
		`SELECT emoji, source FROM webchat_message_reaction WHERE message_id = ? AND actor_id = ?`,
		msgAgreeID, ag.ID,
	).Scan(&gotEmoji, &gotSource))
	assert.Equal(t, "❤️", gotEmoji)
	assert.Equal(t, "trigger:"+created.ID, gotSource)

	var agreeTrace string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx,
		`SELECT COALESCE(rule_trace, '') FROM trigger_fires WHERE event_id = ? AND trigger_id = ?`,
		evAgree.ID, created.ID,
	).Scan(&agreeTrace))
	assert.Contains(t, agreeTrace, `"answer":"agree"`)

	// 5. Idempotency: re-firing same trigger on same message leaves 1 reaction;
	// a second trigger with a different emoji adds a 2nd distinct reaction.
	tr1, err := f.s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	reFireOut := serverTriggerCore{srv: f.srv}.Fire(ctx, hubfire.FireRequest{
		ProjectID: f.projA.ID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    tr1.InitiatorAttribution,
			Ceiling:        tr1.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr1.ID,
			FireID:         uuid.NewString(),
		},
		ActionType: store.TriggerActionReact,
		Payload:    reactActionPayloadFromTrigger(tr1),
		Event:      trigger.FireEventFromStored(evAgree, &hubfire.FireTriggerRef{ID: tr1.ID, Name: tr1.Name}),
		Match:      &hubfire.MatchProvenance{Dialect: "system_one", Class: "success", Answer: "agree"},
		Attempts:   1,
	})
	assert.Equal(t, hubfire.FireStatusFired, reFireOut.Status)

	var countAfterRefire int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgAgreeID).Scan(&countAfterRefire))
	assert.Equal(t, 1, countAfterRefire)

	// Second trigger mapping "agree" -> 👍 adds a second distinct emoji on the same message.
	tr2Rec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/triggers", map[string]any{
		"name":   "p2a-second-trig",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": f.conv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{"type": store.TriggerActionReact, "by_answer": map[string]string{"agree": "👍"}},
	})
	require.Equal(t, http.StatusCreated, tr2Rec.Code, tr2Rec.Body.String())
	var tr2Resp TriggerResponse
	require.NoError(t, json.Unmarshal(tr2Rec.Body.Bytes(), &tr2Resp))
	tr2, err := f.s.GetTrigger(ctx, tr2Resp.ID)
	require.NoError(t, err)
	tr2Out := serverTriggerCore{srv: f.srv}.Fire(ctx, hubfire.FireRequest{
		ProjectID: f.projA.ID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    tr2.InitiatorAttribution,
			Ceiling:        tr2.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr2.ID,
			FireID:         uuid.NewString(),
		},
		ActionType: store.TriggerActionReact,
		Payload:    reactActionPayloadFromTrigger(tr2),
		Event:      trigger.FireEventFromStored(evAgree, &hubfire.FireTriggerRef{ID: tr2.ID, Name: tr2.Name}),
		Match:      &hubfire.MatchProvenance{Dialect: "system_one", Class: "success", Answer: "agree"},
		Attempts:   1,
	})
	assert.Equal(t, hubfire.FireStatusFired, tr2Out.Status)

	var countAfterSecondTrig int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgAgreeID).Scan(&countAfterSecondTrig))
	assert.Equal(t, 2, countAfterSecondTrig)

	// 6. Abstain ("none"): no reaction added, audit trace records class:"uncertain" & reason:"abstained".
	// Disable tr2 so only the choice trigger evaluates.
	patchDisable := doIdentReq(t, f.srv, adminIdent, http.MethodPatch, "/api/v1/projects/"+f.projA.ID+"/triggers/"+tr2.ID, map[string]any{"enabled": false})
	require.Equal(t, http.StatusOK, patchDisable.Code, patchDisable.Body.String())

	mu.Lock()
	nextChoice = "none"
	nextProbs = `{"ack":0.01,"agree":0.01,"humor":0.01,"none":0.97}`
	mu.Unlock()
	msgAbstainID, evAbstain := f.postUserMessageAndEmit(t, "@p2a-e2e-ag why did the build fail?", []string{ag.ID})
	f.dispatchEvent(t, evAbstain)

	var abstainReactCount int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgAbstainID).Scan(&abstainReactCount))
	assert.Equal(t, 0, abstainReactCount)

	var abstainTrace string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx,
		`SELECT COALESCE(rule_trace, '') FROM trigger_fires WHERE event_id = ? AND trigger_id = ?`,
		evAbstain.ID, created.ID,
	).Scan(&abstainTrace))
	assert.Contains(t, abstainTrace, `"class":"uncertain"`)
	assert.Contains(t, abstainTrace, `"reason":"abstained"`)

	// 7. PATCH preset fields updates compiled rules and bumps trigger revision (cache invalidation).
	revBefore := tr1.Revision
	compileAllRec := doIdentReq(t, f.srv, adminIdent, http.MethodPost, "/api/v1/trigger-presets/compile", map[string]any{
		"preset": "chat.auto_react",
		"fields": map[string]any{
			"instance":  instanceName,
			"reactions": "core_celebrate",
		},
	})
	require.Equal(t, http.StatusOK, compileAllRec.Code, compileAllRec.Body.String())
	var compiledCeleb struct {
		Match struct {
			Types []string `json:"types"`
			Rules []struct {
				Dialect string `json:"dialect"`
				Expr    string `json:"expr"`
			} `json:"rules"`
		} `json:"match"`
		Form map[string]any `json:"form"`
	}
	require.NoError(t, json.Unmarshal(compileAllRec.Body.Bytes(), &compiledCeleb))

	// Deliberately keep by_answer to core-only while match rules allow "celebrate"
	// so we also verify end-to-end unmapped answer refusal on the updated revision.
	patchRec := doIdentReq(t, f.srv, adminIdent, http.MethodPatch, "/api/v1/projects/"+f.projA.ID+"/triggers/"+created.ID, map[string]any{
		"match": map[string]any{
			"types": compiledCeleb.Match.Types,
			"rules": compiledCeleb.Match.Rules,
			"form":  compiledCeleb.Form,
		},
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
	trAfterPatch, err := f.s.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Greater(t, trAfterPatch.Revision, revBefore, "PATCH updating preset match rules must bump trigger revision")

	// 8. Unmapped answer end-to-end: provider returns "celebrate" (matched by updated choice rule,
	// but absent from by_answer without fallback) -> fire refused with "unmapped_answer", 0 reactions.
	mu.Lock()
	nextChoice = "celebrate"
	nextProbs = `{"ack":0.01,"agree":0.01,"humor":0.01,"celebrate":0.96,"none":0.01}`
	mu.Unlock()
	msgUnmappedID, evUnmapped := f.postUserMessageAndEmit(t, "@p2a-e2e-ag we shipped the release!", []string{ag.ID})
	f.dispatchEvent(t, evUnmapped)

	var unmappedReactCount int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgUnmappedID).Scan(&unmappedReactCount))
	assert.Equal(t, 0, unmappedReactCount)

	var unmappedStatus, unmappedErr string
	require.NoError(t, f.sqlDB.QueryRowContext(ctx,
		`SELECT status, COALESCE(error, '') FROM trigger_fires WHERE event_id = ? AND trigger_id = ?`,
		evUnmapped.ID, created.ID,
	).Scan(&unmappedStatus, &unmappedErr))
	assert.Equal(t, string(store.TriggerFireStatusRefused), unmappedStatus)
	assert.Equal(t, reactRefusalUnmappedAnswer, unmappedErr)
}

func TestReactAction_FormatHistoryBody_Reducer(t *testing.T) {
	longASCII := strings.Repeat("a", 70)
	longMultibyte := strings.Repeat("é", 70)
	exact64 := strings.Repeat("z", 64)

	cases := []struct {
		name         string
		actor        string
		glyph        string
		emojiName    string
		definitionID string
		triggerName  string
		want         string
	}{
		{
			name:         "normal single-line trigger name",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "12345678-aaaa-bbbb-cccc-dddddddddddd",
			triggerName:  "auto-ack",
			want:         "helper-agent reacted 👍 (+1) via trigger auto-ack",
		},
		{
			name:         "multi-line and extra whitespace collapsed to single spaces",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "12345678-aaaa-bbbb-cccc-dddddddddddd",
			triggerName:  "  line1\n\r\n  line2\t\tline3  \u0085line4 ",
			want:         "helper-agent reacted 👍 (+1) via trigger line1 line2 line3 line4",
		},
		{
			name:         "control characters stripped",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "12345678-aaaa-bbbb-cccc-dddddddddddd",
			triggerName:  "ack\x00\x07\x1b[31m\x7f\u009b-bot",
			want:         "helper-agent reacted 👍 (+1) via trigger ack[31m-bot",
		},
		{
			name:         "unicode bidi override format character stripped",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "12345678-aaaa-bbbb-cccc-dddddddddddd",
			triggerName:  "a\u202eb",
			want:         "helper-agent reacted 👍 (+1) via trigger ab",
		},
		{
			name:         "unicode zero-width format character stripped",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "12345678-aaaa-bbbb-cccc-dddddddddddd",
			triggerName:  "a\u200bb",
			want:         "helper-agent reacted 👍 (+1) via trigger ab",
		},
		{
			name:         "ascii longer than 64 runes truncated to 64",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "12345678-aaaa-bbbb-cccc-dddddddddddd",
			triggerName:  longASCII,
			want:         "helper-agent reacted 👍 (+1) via trigger " + strings.Repeat("a", 64),
		},
		{
			name:         "multibyte longer than 64 runes truncated on rune boundary",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "12345678-aaaa-bbbb-cccc-dddddddddddd",
			triggerName:  longMultibyte,
			want:         "helper-agent reacted 👍 (+1) via trigger " + strings.Repeat("é", 64),
		},
		{
			name:         "exact 64 runes preserved",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "12345678-aaaa-bbbb-cccc-dddddddddddd",
			triggerName:  exact64,
			want:         "helper-agent reacted 👍 (+1) via trigger " + exact64,
		},
		{
			name:         "empty trigger name falls back to first 8 chars of definition id",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "abcdef12-3456-7890-abcd-ef1234567890",
			triggerName:  "",
			want:         "helper-agent reacted 👍 (+1) via trigger abcdef12",
		},
		{
			name:         "whitespace and control chars only falls back to short id",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "abcdef12-3456-7890-abcd-ef1234567890",
			triggerName:  " \t\r\n\x00\x07\x1f\x7f ",
			want:         "helper-agent reacted 👍 (+1) via trigger abcdef12",
		},
		{
			name:         "short definition id under 8 chars preserved on fallback",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "tr-1",
			triggerName:  "",
			want:         "helper-agent reacted 👍 (+1) via trigger tr-1",
		},
		{
			name:         "no authority omits suffix byte-identically",
			actor:        "helper-agent",
			glyph:        "👍",
			emojiName:    "+1",
			definitionID: "",
			triggerName:  "ignored-without-authority",
			want:         "helper-agent reacted 👍 (+1)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatReactHistoryBody(tc.actor, tc.glyph, tc.emojiName, tc.definitionID, tc.triggerName)
			assert.Equal(t, tc.want, got)
			assert.True(t, utf8.ValidString(got))
			if tc.definitionID != "" {
				suffix := strings.TrimPrefix(got, fmt.Sprintf("%s reacted %s (%s) via trigger ", tc.actor, tc.glyph, tc.emojiName))
				assert.LessOrEqual(t, utf8.RuneCountInString(suffix), 64)
			}
		})
	}
}

func TestReactAction_Fire_HistoryProvenanceFallbackAndNoAuthority(t *testing.T) {
	f := newReactTestFixture(t)
	ctx := context.Background()
	ag := f.addAgent(t, f.projA.ID, "prov-agent", "running", "", true)
	act := &reactAction{srv: f.srv}

	newAuthorized := func(t *testing.T, msgID string) *authorizedReactFire {
		t.Helper()
		targetMsg, err := f.s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		return &authorizedReactFire{
			glyph:           "👍",
			emojiName:       "+1",
			projectID:       f.projA.ID,
			conv:            f.conv,
			conversationKey: f.topicID,
			targetMsg:       targetMsg,
			targets: []authorizedReactTarget{
				{
					agent:             ag,
					addresseeIdentity: &agentIdentityWrapper{&AgentTokenClaims{Claims: jwt.Claims{Subject: ag.ID}, ProjectID: ag.ProjectID}},
				},
			},
			wcs: f.srv.webChatStore,
		}
	}

	t.Run("missing trigger falls back to short id without refusal", func(t *testing.T) {
		msgID, _ := f.postUserMessageAndEmit(t, "@prov-agent missing trigger check", []string{ag.ID})
		missingID := "deadbeef-1111-2222-3333-444444444444"
		out, err := act.Fire(ctx, hubfire.FireRequest{
			ProjectID: f.projA.ID,
			Authority: hubfire.RecordedAuthority{
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   missingID,
				FireID:         uuid.NewString(),
			},
		}, newAuthorized(t, msgID))
		require.NoError(t, err)
		assert.Equal(t, hubfire.FireStatusFired, out.Status)
		require.NotEmpty(t, out.ResultRef)

		var histBody string
		require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT msg FROM messages WHERE id = ?`, out.ResultRef).Scan(&histBody))
		assert.Equal(t, fmt.Sprintf("%s reacted 👍 (+1) via trigger deadbeef", ag.Name), histBody)
	})

	t.Run("cross-project trigger falls back to short id without leaking other project name", func(t *testing.T) {
		otherTr := &store.Trigger{
			ID:             "cafebabe-9999-8888-7777-666666666666",
			ProjectID:      f.projB.ID,
			Name:           "secret-other-project-trigger",
			Status:         store.TriggerStatusActive,
			StatusReason:   store.TriggerStatusReasonNone,
			SourceKind:     store.TriggerSourceKindChat,
			SourceID:       f.conv.ID,
			MatchTypes:     []string{"chat.message.text"},
			MatchDialect:   "cel",
			ActionType:     store.TriggerActionReact,
			ActionPayload:  `{"emoji":"👍","emojiName":"+1"}`,
			SubjectDialect: "cel",
			SubjectMode:    store.TriggerSubjectModeNew,
			CreatedBy:      f.owner.ID,
		}
		require.NoError(t, f.s.CreateTrigger(ctx, otherTr))

		msgID, _ := f.postUserMessageAndEmit(t, "@prov-agent cross project check", []string{ag.ID})
		out, err := act.Fire(ctx, hubfire.FireRequest{
			ProjectID: f.projA.ID,
			Authority: hubfire.RecordedAuthority{
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   otherTr.ID,
				FireID:         uuid.NewString(),
			},
		}, newAuthorized(t, msgID))
		require.NoError(t, err)
		assert.Equal(t, hubfire.FireStatusFired, out.Status)
		require.NotEmpty(t, out.ResultRef)

		var histBody string
		require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT msg FROM messages WHERE id = ?`, out.ResultRef).Scan(&histBody))
		assert.Equal(t, fmt.Sprintf("%s reacted 👍 (+1) via trigger cafebabe", ag.Name), histBody)
		assert.NotContains(t, histBody, "secret-other-project-trigger")
	})

	t.Run("no authority omits trigger suffix", func(t *testing.T) {
		msgID, _ := f.postUserMessageAndEmit(t, "@prov-agent no authority check", []string{ag.ID})
		out, err := act.Fire(ctx, hubfire.FireRequest{
			ProjectID: f.projA.ID,
		}, newAuthorized(t, msgID))
		require.NoError(t, err)
		assert.Equal(t, hubfire.FireStatusFired, out.Status)
		require.NotEmpty(t, out.ResultRef)

		var histBody string
		require.NoError(t, f.sqlDB.QueryRowContext(ctx, `SELECT msg FROM messages WHERE id = ?`, out.ResultRef).Scan(&histBody))
		assert.Equal(t, fmt.Sprintf("%s reacted 👍 (+1)", ag.Name), histBody)
	})
}
