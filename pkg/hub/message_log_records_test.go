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

// ---------------------------------------------------------------------------
// ptone/scion#3852: the message log holds one message record per message.
// Lifecycle lines are tagged log_kind=event and name sender and recipient,
// so the Messages view (which leaves event entries out) shows no
// "unknown -> unknown" rows and no duplicates.
// ---------------------------------------------------------------------------

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newJSONMessageLogger captures the dedicated message log as JSON lines.
func newJSONMessageLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// messageLogEntries parses every captured message log line.
func messageLogEntries(t *testing.T, buf *syncBuffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "line: %s", line)
		out = append(out, rec)
	}
	return out
}

// messageRecords returns the entries the Messages view lists: no
// log_kind=event tag and a sender or recipient. It fails the test on an
// untagged entry without sender or recipient (an "unknown" row).
func messageRecords(t *testing.T, entries []map[string]any) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for _, e := range entries {
		if e[logging.AttrLogKind] == logging.LogKindEvent {
			continue
		}
		sender, _ := e[logging.AttrSender].(string)
		recipient, _ := e[logging.AttrRecipient].(string)
		if sender == "" && recipient == "" {
			t.Errorf("untagged message log entry without sender or recipient: %v", e)
			continue
		}
		recs = append(recs, e)
	}
	return recs
}

func findMessageLogEntry(t *testing.T, entries []map[string]any, msg string) map[string]any {
	t.Helper()
	for _, e := range entries {
		if e["msg"] == msg {
			return e
		}
	}
	t.Fatalf("no %q entry in message log: %v", msg, entries)
	return nil
}

// Through handleAgentMessage: "message received for delivery" is the
// record; the agent DM dispatch line is a lifecycle entry with sender and
// recipient.
func TestMessageLog_AgentDM_HandleAgentMessage_OneRecord(t *testing.T) {
	srv, _, _, sender, target, _, _, _ := paritySetup(t)
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	rr := sendViaStructured(t, srv, sender, target, "records-structured")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	entries := messageLogEntries(t, buf)
	recs := messageRecords(t, entries)
	require.Len(t, recs, 1, "exactly one message record: %v", entries)
	assert.Equal(t, "message received for delivery", recs[0]["msg"])
	assert.Equal(t, "records-structured", recs[0]["message_content"])

	dm := findMessageLogEntry(t, entries, "agent DM: message dispatched")
	assert.Equal(t, logging.LogKindEvent, dm[logging.AttrLogKind])
	assert.Equal(t, "agent:"+sender.Slug, dm[logging.AttrSender])
	assert.Equal(t, sender.ID, dm[logging.AttrSenderID])
	assert.Equal(t, "agent:"+target.Slug, dm[logging.AttrRecipient])
	assert.Equal(t, target.ID, dm[logging.AttrRecipientID])
	assert.NotContains(t, dm, "message_content", "lifecycle entry carries no body")
}

// Through the outbound adapter (ExecuteAgentDM without RecordLogged): the
// operation writes the single record; its dispatch line is an event.
func TestMessageLog_AgentDM_Outbound_OneRecord(t *testing.T) {
	srv, _, _, sender, target, convID, _, _ := paritySetup(t)
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	rr := sendViaOutbound(t, srv, sender, convID, "records-outbound")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	recs := messageRecords(t, messageLogEntries(t, buf))
	require.Len(t, recs, 1, "exactly one message record")
	rec := recs[0]
	assert.Equal(t, "message handed to delivery", rec["msg"])
	assert.Equal(t, "agent:"+sender.Slug, rec[logging.AttrSender])
	assert.Equal(t, "agent:"+target.Slug, rec[logging.AttrRecipient])
	assert.Equal(t, target.ID, rec[logging.AttrRecipientID])
	assert.Equal(t, "records-outbound", rec["message_content"])
	assert.Equal(t, convID, rec["conversation_id"])
}

// Direct ExecuteAgentDM calls: the record is written unless the caller
// already logged it.
func TestMessageLog_ExecuteAgentDM_RecordLogged(t *testing.T) {
	for _, tc := range []struct {
		name         string
		recordLogged bool
		wantRecords  int
	}{
		{"not yet logged", false, 1},
		{"already logged", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _, sender, target, _, _, _ := paritySetup(t)
			logger, buf := newJSONMessageLogger()
			srv.SetMessageLogger(logger)

			_, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
				SenderAgent: sender,
				SenderIdentity: &agentIdentityWrapper{&AgentTokenClaims{
					Claims:    jwt.Claims{Subject: sender.ID},
					ProjectID: sender.ProjectID,
					Ancestry:  sender.Ancestry,
				}},
				TargetAgent:  target,
				Msg:          "records-direct",
				Type:         "instruction",
				ProjectID:    sender.ProjectID,
				RecordLogged: tc.recordLogged,
			})
			require.Nil(t, dmErr)

			entries := messageLogEntries(t, buf)
			assert.Len(t, messageRecords(t, entries), tc.wantRecords)
			dm := findMessageLogEntry(t, entries, "agent DM: message dispatched")
			assert.Equal(t, "agent:"+sender.Slug, dm[logging.AttrSender])
			assert.Equal(t, "agent:"+target.Slug, dm[logging.AttrRecipient])
		})
	}
}

// The agent reply to a user line names sender and recipient.
func TestMessageLog_OutboundMessageSent_HasSenderAndRecipient(t *testing.T) {
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()

	threadRef := "thread:" + project.ID + ":records-outbound-user"
	conv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "group",
		Surface:     "discord",
		ExternalRef: threadRef,
		ProjectID:   &project.ID,
		DriftState:  "active",
	})
	require.NoError(t, err)

	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)
	// The broker path writes the record from the proxy; capture it too.
	if bp := srv.GetMessageBrokerProxy(); bp != nil {
		bp.messageLog = logger
	}

	rr := postOutboundWithConv(t, srv, project.ID, agent.ID, user.Email, "records reply", conv.ID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	// The proxy may log from a subscriber goroutine.
	require.Eventually(t, func() bool {
		return len(messageRecords(t, messageLogEntries(t, buf))) >= 1
	}, 5*time.Second, 10*time.Millisecond, "no message record written")
	// A late duplicate must not follow.
	require.Never(t, func() bool {
		return len(messageRecords(t, messageLogEntries(t, buf))) > 1
	}, 200*time.Millisecond, 10*time.Millisecond, "a second message record was written")
	entries := messageLogEntries(t, buf)
	recs := messageRecords(t, entries)
	require.Len(t, recs, 1, "exactly one message record: %v", entries)
	assert.Equal(t, "records reply", recs[0]["message_content"])
	line := findMessageLogEntry(t, entries, "outbound message sent")
	assert.Equal(t, "agent:"+agent.Slug, line[logging.AttrSender])
	assert.NotEmpty(t, line[logging.AttrRecipient])
	assert.NotEmpty(t, line[logging.AttrRecipientID])
}

// group[] members: every member gets one record, written before the
// outcome, so a member whose dispatch is refused (stopped agent) keeps its
// record; user members get one too. The summary line is a lifecycle entry
// with sender and recipient.
func TestMessageLog_GroupMessage_RecordPerMember(t *testing.T) {
	srv, s := testServer(t)
	projectID, _ := setupGroupTest(t, s, "3852-grp", map[string]string{
		"rec-grp-a":       string(state.PhaseRunning),
		"rec-grp-b":       string(state.PhaseRunning),
		"rec-grp-stopped": string(state.PhaseStopped),
	})
	member := &store.User{
		ID:      tid("rec-grp-user"),
		Email:   "rec-grp-user@test.example",
		Role:    store.UserRoleMember,
		Status:  "active",
		Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(context.Background(), member))
	srv.SetDispatcher(&brokerMockDispatcher{})
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/projects/"+projectID+"/agents/rec-grp-a/message",
		MessageRequest{StructuredMessage: &messages.StructuredMessage{
			Version:   messages.Version,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Sender:    "user:3852",
			SenderID:  DevUserID,
			Recipient: "group[agent:rec-grp-a,agent:rec-grp-b,agent:rec-grp-stopped,user:" + member.ID + "]",
			Msg:       "group records",
			Type:      messages.TypeInstruction,
		}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	entries := messageLogEntries(t, buf)
	summary := findMessageLogEntry(t, entries, "set message dispatched")
	assert.Equal(t, logging.LogKindEvent, summary[logging.AttrLogKind])
	assert.NotEmpty(t, summary[logging.AttrSender])
	assert.NotEmpty(t, summary[logging.AttrRecipient])

	recs := messageRecords(t, entries)
	var recipients []string
	for _, r := range recs {
		assert.Equal(t, "set message handed to member", r["msg"])
		assert.Equal(t, summary[logging.AttrSender], r[logging.AttrSender])
		recipients = append(recipients, r[logging.AttrRecipient].(string))
	}
	require.Len(t, recipients, 4, "one record per member: %v", entries)
	assert.Contains(t, recipients, "agent:rec-grp-a")
	assert.Contains(t, recipients, "agent:rec-grp-b")
	assert.Contains(t, recipients, "agent:rec-grp-stopped")
}

// recordsForRecipient returns the message records addressed to recipient.
func recordsForRecipient(t *testing.T, entries []map[string]any, recipient string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range messageRecords(t, entries) {
		if r[logging.AttrRecipient] == recipient {
			out = append(out, r)
		}
	}
	return out
}

// Web chat v2: the primary agent and an @mentioned agent each get exactly
// one record, written by the dispatch choke point.
func TestMessageLog_ChatV2_PrimaryAndMention_OneRecordEach(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	srv.SetDispatcher(&brokerMockDispatcher{})
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	for _, slug := range []string{"rec-chat-primary", "rec-chat-second"} {
		require.NoError(t, s.CreateAgent(t.Context(), &store.Agent{
			ID: tid(slug), ProjectID: proj.ID, Name: slug, Slug: slug,
			Phase: "running", OwnerID: DevUserID, CreatedBy: DevUserID,
		}))
	}
	topicID := tid("rec-chat-topic")
	require.NoError(t, wcs.CreateTopic(t.Context(), WebChatTopic{
		ID: topicID, ProjectID: proj.ID, Name: "rec-chat-topic", CreatedBy: "dev",
		CreatedAt: time.Now().UTC(), DefaultAgent: "rec-chat-primary",
	}))
	setTopicConversationID(t, db, s, topicID, proj.ID)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages",
		map[string]interface{}{"content": "records check @rec-chat-second"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	entries := messageLogEntries(t, buf)
	assert.Len(t, recordsForRecipient(t, entries, "agent:rec-chat-primary"), 1, "primary: %v", entries)
	assert.Len(t, recordsForRecipient(t, entries, "agent:rec-chat-second"), 1, "mention: %v", entries)
}

// Scheduled messages get exactly one record.
func TestMessageLog_Scheduler_OneRecord(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	projectID := tid("rec-sched-project")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "rec-sched-project", Slug: "rec-sched-project",
	}))
	brokerID := tid("rec-sched-broker")
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "rec-sched-broker", Slug: "rec-sched-broker",
		Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projectID, BrokerID: brokerID, BrokerName: "rec-sched-broker",
		Status: store.BrokerStatusOnline,
	}))
	agentID := tid("rec-sched-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID: agentID, Name: "rec-sched-agent", Slug: "rec-sched-agent",
		ProjectID: projectID, RuntimeBrokerID: brokerID, Phase: "running",
	}))
	srv.SetDispatcher(&recordingDispatcher{})
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	payload, _ := json.Marshal(MessageEventPayload{AgentName: "rec-sched-agent", Message: "scheduled records"})
	evt := withAgentRevision(t, srv, store.ScheduledEvent{
		ID: api.NewUUID(), ProjectID: projectID, EventType: "message",
		Payload: string(payload), Status: store.ScheduledEventPending, CreatedBy: agentID,
	}, agentID)
	require.NoError(t, fireScheduledActionForTest(ctx, srv, "message", evt))

	recs := messageRecords(t, messageLogEntries(t, buf))
	require.Len(t, recs, 1)
	assert.Equal(t, "agent:rec-sched-agent", recs[0][logging.AttrRecipient])
	assert.Equal(t, "scheduled records", recs[0]["message_content"])
}

// Agent notifications get exactly one record.
func TestMessageLog_Notification_OneRecord(t *testing.T) {
	env := setupNotificationTest(t)
	logger, buf := newJSONMessageLogger()
	env.nd.messageLog = logger
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	recs := recordsForRecipient(t, messageLogEntries(t, buf), "agent:"+env.subscriber.Slug)
	require.Len(t, recs, 1)
}

// Mention copies from processMentions get exactly one record each.
func TestMessageLog_ProcessMentions_OneRecord(t *testing.T) {
	srv, s := testServer(t)
	_, agents := setupGroupTest(t, s, "3852-mention", map[string]string{
		"rec-mention-primary": string(state.PhaseRunning),
		"rec-mention-target":  string(state.PhaseRunning),
	})
	srv.SetDispatcher(&brokerMockDispatcher{})
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	primary := agents["rec-mention-primary"]
	orig := &messages.StructuredMessage{
		Sender: "user:tester", SenderID: tid("user-tester"),
		Recipient: "agent:" + primary.Slug, Msg: "hello @rec-mention-target",
		Type: messages.TypeInstruction, Version: messages.Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	ctx := contextWithIdentity(context.Background(),
		NewAuthenticatedUser(tid("user-tester"), "tester@example.com", "Tester", "admin", "web"))
	results := srv.processMentions(ctx, []string{"rec-mention-target"}, primary, orig, "", "")
	require.Len(t, results, 1)
	require.Equal(t, "delivered", results[0].Status, "%+v", results[0])

	recs := recordsForRecipient(t, messageLogEntries(t, buf), "agent:rec-mention-target")
	require.Len(t, recs, 1)
}

// Routed inbound: the primary and an @mentioned agent each get exactly
// one record (written before dispatch); the delivered lines are events.
func TestMessageLog_RoutedInbound_PrimaryAndMention_OneRecordEach(t *testing.T) {
	env := setupRoutedTestEnv(t)
	logger, buf := newJSONMessageLogger()
	env.srv.SetMessageLogger(logger)

	rec := env.doRoutedRequest(t, routedInboundRequest{
		ProjectID:    env.project.ID,
		DefaultAgent: "alpha",
		Surface:      "slack",
		ExternalRef:  "slack:C123:routed-rec",
		Message: &messages.StructuredMessage{
			Version: messages.Version,
			Channel: "slack",
			Sender:  "user:" + env.user.Email,
			Msg:     "records check @beta",
			Type:    messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	alphaMsgs, err := env.store.ListMessages(context.Background(), store.MessageFilter{AgentID: env.agent1.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, alphaMsgs.Items, 1)
	wantConvID := alphaMsgs.Items[0].ConversationID
	require.NotEmpty(t, wantConvID)

	entries := messageLogEntries(t, buf)
	alphaRecs := recordsForRecipient(t, entries, "agent:alpha")
	require.Len(t, alphaRecs, 1, "primary: %v", entries)
	assert.Equal(t, "agent:alpha", alphaRecs[0][logging.AttrRecipient])
	assert.Equal(t, env.agent1.ID, alphaRecs[0][logging.AttrRecipientID])
	assert.Equal(t, wantConvID, alphaRecs[0]["conversation_id"])

	betaRecs := recordsForRecipient(t, entries, "agent:beta")
	require.Len(t, betaRecs, 1, "mention: %v", entries)
	assert.Equal(t, "agent:beta", betaRecs[0][logging.AttrRecipient])
	assert.Equal(t, env.agent2.ID, betaRecs[0][logging.AttrRecipientID])
	assert.Equal(t, wantConvID, betaRecs[0]["conversation_id"])

	assert.Len(t, messageRecords(t, entries), 2, "no other records: %v", entries)
	delivered := findMessageLogEntry(t, entries, "routed inbound message delivered")
	assert.Equal(t, logging.LogKindEvent, delivered[logging.AttrLogKind])
}

// Outbound to a user through the broker proxy (recordLogged true): the
// proxy's delivery line is the one record and the hub line is an event.
func TestMessageLog_OutboundToUser_BrokerPath_OneRecord(t *testing.T) {
	srv, _, project, agent, user := def141BrokerSetup(t)
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)
	bp := srv.GetMessageBrokerProxy()
	require.NotNil(t, bp)
	bp.messageLog = logger

	rr := postOutboundNoConv(t, srv, project.ID, agent.ID, user.Email, "records broker reply")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	// deliverToUser runs on a subscriber goroutine.
	require.Eventually(t, func() bool {
		return len(messageRecords(t, messageLogEntries(t, buf))) >= 1
	}, 5*time.Second, 10*time.Millisecond, "no message record written")
	// A late duplicate must not follow.
	require.Never(t, func() bool {
		return len(messageRecords(t, messageLogEntries(t, buf))) > 1
	}, 200*time.Millisecond, 10*time.Millisecond, "a second message record was written")
	entries := messageLogEntries(t, buf)
	recs := messageRecords(t, entries)
	require.Len(t, recs, 1, "exactly one message record: %v", entries)
	assert.Equal(t, "user message delivered via broker", recs[0]["msg"])
	assert.Equal(t, "records broker reply", recs[0]["message_content"])
	sent := findMessageLogEntry(t, entries, "outbound message sent")
	assert.Equal(t, logging.LogKindEvent, sent[logging.AttrLogKind])
}

// Notification sweep retry: exactly one record.
func TestMessageLog_NotificationRetry_OneRecord(t *testing.T) {
	env := setupNotificationTest(t)
	logger, buf := newJSONMessageLogger()
	env.nd.messageLog = logger
	ctx := context.Background()

	require.NoError(t, env.store.CreateNotification(ctx, &store.Notification{
		ID:             api.NewUUID(),
		SubscriptionID: env.sub.ID,
		AgentID:        env.watched.ID,
		ProjectID:      env.project.ID,
		SubscriberType: store.SubscriberTypeAgent,
		SubscriberID:   env.subscriber.Slug,
		Status:         "COMPLETED",
		Message:        "watched-agent has reached a state of COMPLETED",
		Dispatched:     false,
		CreatedAt:      time.Now().Add(-2 * time.Minute),
	}))
	notifs, err := env.store.GetUndispatchedAgentNotifications(ctx, "")
	require.NoError(t, err)
	require.Len(t, notifs, 1)

	env.nd.RetryDispatch(ctx, &notifs[0])
	require.Len(t, env.dispatcher.getCalls(), 1)

	recs := recordsForRecipient(t, messageLogEntries(t, buf), "agent:"+env.subscriber.Slug)
	require.Len(t, recs, 1)
}

// Artifact review notices: exactly one record.
func TestMessageLog_ArtifactReview_OneRecord(t *testing.T) {
	srv, s := testServer(t)
	_, agents := setupGroupTest(t, s, "3852-review", map[string]string{
		"rec-review-owner": string(state.PhaseRunning),
	})
	srv.SetDispatcher(&brokerMockDispatcher{})
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	owner := agents["rec-review-owner"]
	require.NoError(t, srv.deliverArtifactReview(context.Background(), artifacts.ReviewNotice{
		ArtifactID:   "rec-review-artifact",
		Seq:          2,
		OwnerKind:    artifacts.PrincipalKindAgent,
		OwnerRef:     owner.ID,
		ReviewerKind: artifacts.PrincipalKindUser,
		ReviewerRef:  DevUserID,
	}))

	recs := recordsForRecipient(t, messageLogEntries(t, buf), "agent:rec-review-owner")
	require.Len(t, recs, 1)
}

// DELIVERY_FAILED and DELIVERY_DEFERRED notices: one record each.
func TestMessageLog_DeliveryNotices_OneRecordEach(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	sender := setupBrokerTestAgent(t, s, projectID, "rec-notice-sender", "running")

	events := NewChannelEventPublisher()
	defer events.Close()
	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()
	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	logger, buf := newJSONMessageLogger()
	proxy.messageLog = logger

	msg := messages.NewInstruction("agent:rec-notice-sender", "agent:rec-notice-target", "hello")
	msg.SenderID = sender.ID
	ctx := context.Background()
	proxy.publishDeliveryFailed(ctx, projectID, "rec-notice-target", msg, errors.New("broker refused"))
	proxy.publishDeliveryDeferred(ctx, "rec-notice-target", msg)

	recs := recordsForRecipient(t, messageLogEntries(t, buf), "agent:rec-notice-sender")
	require.Len(t, recs, 2, "one record per notice")
	assert.Contains(t, recs[0]["message_content"], "delivery failed")
	assert.Contains(t, recs[1]["message_content"], "reincarnating")
}

// postBroadcast sends a project broadcast as the dev user.
func postBroadcast(t *testing.T, srv *Server, projectID, body string) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/broadcast", projectID), map[string]interface{}{
		"structured_message": &messages.StructuredMessage{
			Sender: "user:test", Msg: body, Type: messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
}

// Direct broadcast: one record per recipient; the summary is an event.
func TestMessageLog_BroadcastDirect_RecordPerRecipient(t *testing.T) {
	srv, s := testServer(t)
	projectID, _ := setupGroupTest(t, s, "3852-bcast", map[string]string{
		"rec-bcast-a": string(state.PhaseRunning),
		"rec-bcast-b": string(state.PhaseRunning),
	})
	srv.SetDispatcher(&brokerMockDispatcher{})
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	postBroadcast(t, srv, projectID, "records broadcast")

	entries := messageLogEntries(t, buf)
	assert.Len(t, recordsForRecipient(t, entries, "agent:rec-bcast-a"), 1, "%v", entries)
	assert.Len(t, recordsForRecipient(t, entries, "agent:rec-bcast-b"), 1, "%v", entries)
	assert.Len(t, messageRecords(t, entries), 2, "no summary record: %v", entries)
	summary := findMessageLogEntry(t, entries, "broadcast message published")
	assert.Equal(t, logging.LogKindEvent, summary[logging.AttrLogKind])
}

// A broadcast that reaches no recipient still appears once: the summary
// is its record.
func TestMessageLog_Broadcast_NoRecipients_SummaryIsRecord(t *testing.T) {
	srv, s := testServer(t)
	projectID, _ := setupGroupTest(t, s, "3852-bcast-none", map[string]string{
		"rec-bcast-stopped": string(state.PhaseStopped),
	})
	srv.SetDispatcher(&brokerMockDispatcher{})
	logger, buf := newJSONMessageLogger()
	srv.SetMessageLogger(logger)

	postBroadcast(t, srv, projectID, "records broadcast none")

	recs := messageRecords(t, messageLogEntries(t, buf))
	require.Len(t, recs, 1)
	assert.Equal(t, "broadcast message published", recs[0]["msg"])
}

// Regression test for ptone/scion#10624: a large broadcast body must never
// emit an unbounded message_content log line (either in the broadcast summary
// or in per-recipient delivery records).
func TestMessageLog_Broadcast_LargeBodyBounded(t *testing.T) {
	const (
		maxLogLineBytes = 4096
		sentinel        = "BROADCAST_TAIL_SENTINEL_NEVER_LOGGED"
	)
	largeBody := strings.Repeat("a", 256*1024-len(sentinel)) + sentinel

	assertBounded := func(t *testing.T, buf *syncBuffer) {
		t.Helper()
		raw := strings.TrimSpace(buf.String())
		require.NotEmpty(t, raw)
		lines := strings.Split(raw, "\n")
		for i, line := range lines {
			assert.LessOrEqual(t, len(line), maxLogLineBytes, "log line %d length %d exceeds bound %d", i, len(line), maxLogLineBytes)
			assert.NotContains(t, line, sentinel, "log line %d leaked untruncated message tail", i)
			assert.NotContains(t, line, largeBody, "log line %d leaked full message body", i)
		}
		entries := messageLogEntries(t, buf)
		summary := findMessageLogEntry(t, entries, "broadcast message published")
		assert.Equal(t, true, summary["message_content_truncated"])
		assert.EqualValues(t, len(largeBody), summary["message_content_len"])
	}

	t.Run("no recipients", func(t *testing.T) {
		srv, s := testServer(t)
		projectID, _ := setupGroupTest(t, s, "10624-bcast-none", map[string]string{
			"bcast-stopped": string(state.PhaseStopped),
		})
		srv.SetDispatcher(&brokerMockDispatcher{})
		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		postBroadcast(t, srv, projectID, largeBody)
		assertBounded(t, buf)
	})

	t.Run("running recipient direct fan-out", func(t *testing.T) {
		srv, s := testServer(t)
		projectID, _ := setupGroupTest(t, s, "10624-bcast-run", map[string]string{
			"bcast-running": string(state.PhaseRunning),
		})
		srv.SetDispatcher(&brokerMockDispatcher{})
		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		postBroadcast(t, srv, projectID, largeBody)
		assertBounded(t, buf)
	})
}

// Broadcast through the broker proxy: one record per recipient from the
// proxy's delivery; the summary is an event.
func TestMessageLog_BroadcastProxy_RecordPerRecipient(t *testing.T) {
	srv, s := testServer(t)
	projectID, agents := setupGroupTest(t, s, "3852-bcast-proxy", map[string]string{
		"rec-bproxy-a": string(state.PhaseRunning),
		"rec-bproxy-b": string(state.PhaseRunning),
	})
	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	bus := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = bus.Close() })
	proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	logger, buf := newJSONMessageLogger()
	proxy.messageLog = logger
	proxy.Start()
	t.Cleanup(proxy.Stop)
	srv.SetMessageBrokerProxy(proxy)
	srv.SetMessageLogger(logger)
	for slug := range agents {
		proxy.subscribeAgent(projectID, slug)
	}

	postBroadcast(t, srv, projectID, "records broadcast proxy")

	require.Eventually(t, func() bool {
		entries := messageLogEntries(t, buf)
		return len(recordsForRecipient(t, entries, "agent:rec-bproxy-a")) >= 1 &&
			len(recordsForRecipient(t, entries, "agent:rec-bproxy-b")) >= 1
	}, 5*time.Second, 10*time.Millisecond, "per-recipient records not written")
	// No late duplicate or summary record may follow.
	require.Never(t, func() bool {
		return len(messageRecords(t, messageLogEntries(t, buf))) > 2
	}, 200*time.Millisecond, 10*time.Millisecond, "an extra message record was written")
	entries := messageLogEntries(t, buf)
	assert.Len(t, recordsForRecipient(t, entries, "agent:rec-bproxy-a"), 1, "%v", entries)
	assert.Len(t, recordsForRecipient(t, entries, "agent:rec-bproxy-b"), 1, "%v", entries)
	assert.Len(t, messageRecords(t, entries), 2, "no summary record: %v", entries)
	summary := findMessageLogEntry(t, entries, "broadcast message published")
	assert.Equal(t, logging.LogKindEvent, summary[logging.AttrLogKind])
}

// newRecordTestProxy builds a broker proxy whose message log is captured.
func newRecordTestProxy(t *testing.T, s store.Store, dispatcher AgentDispatcher) (*MessageBrokerProxy, *syncBuffer) {
	t.Helper()
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	b := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = b.Close() })
	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	logger, buf := newJSONMessageLogger()
	proxy.messageLog = logger
	return proxy, buf
}

// The proxy's agent delivery writes one record before the migration gate
// and the dispatch outcome: a deferred (migrating) recipient and a failed
// dispatch each keep exactly one record.
func TestMessageLog_DeliverToAgent_DeferredAndFailed_OneRecord(t *testing.T) {
	t.Run("deferred", func(t *testing.T) {
		s := newBrokerTestStore(t)
		projectID := setupBrokerTestProject(t, s)
		sender := setupBrokerTestAgent(t, s, projectID, "rec-dta-sender", "running")
		target := setupBrokerTestAgent(t, s, projectID, "rec-dta-target", string(state.PhaseStopping))
		target.ReincarnationState = store.ReincarnationStatePending
		require.NoError(t, s.UpdateAgent(context.Background(), target))
		dispatcher := &brokerMockDispatcher{}
		proxy, buf := newRecordTestProxy(t, s, dispatcher)

		msg := messages.NewInstruction("agent:"+sender.Slug, "agent:"+target.Slug, "records deferred")
		msg.SenderID = sender.ID
		msg.RecipientID = target.ID
		proxy.deliverToAgent(context.Background(), projectID, target.Slug, msg)

		for _, d := range dispatcher.getMessages() {
			require.NotEqual(t, target.Slug, d.agentSlug, "a migrating agent must not be dispatched to")
		}
		recs := recordsForRecipient(t, messageLogEntries(t, buf), "agent:"+target.Slug)
		require.Len(t, recs, 1)
		assert.Equal(t, "records deferred", recs[0]["message_content"])
	})
	t.Run("dispatch failed", func(t *testing.T) {
		s := newBrokerTestStore(t)
		projectID := setupBrokerTestProject(t, s)
		target := setupBrokerTestAgent(t, s, projectID, "rec-dtf-target", "running")
		proxy, buf := newRecordTestProxy(t, s, &recordingDispatcher{returnErr: errors.New("broker refused")})

		msg := messages.NewInstruction("user:alice", "agent:"+target.Slug, "records failed")
		msg.RecipientID = target.ID
		proxy.deliverToAgent(context.Background(), projectID, target.Slug, msg)

		entries := messageLogEntries(t, buf)
		recs := recordsForRecipient(t, entries, "agent:"+target.Slug)
		require.Len(t, recs, 1, "%v", entries)
		assert.Equal(t, "records failed", recs[0]["message_content"])
		for _, e := range entries {
			assert.NotEqual(t, "broker message delivered", e["msg"], "a failed dispatch is not delivered")
		}
	})
}

// The legacy broker inbound endpoint writes one record before the
// dispatch: one on success (the delivered line is an event) and one when
// the dispatch fails.
func TestMessageLog_BrokerInbound_OneRecord(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dispErr  error
		wantCode int
	}{
		{"delivered", nil, http.StatusOK},
		{"dispatch failed", errors.New("broker refused"), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupDEF135(t)
			f.dispatcher.returnErr = tc.dispErr
			logger, buf := newJSONMessageLogger()
			f.srv.SetMessageLogger(logger)

			msg := &messages.StructuredMessage{
				Version:   messages.Version,
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Channel:   "discord",
				Sender:    f.senderRef,
				// Caller text without RecipientID; the record must carry the
				// hub's resolved agent recipient and effective conversation.
				Recipient: "agent:caller-placeholder",
				Msg:       "records inbound",
				Type:      messages.TypeInstruction,
			}
			rec := f.sendBrokerInbound(t, msg, "discord", "discord:chan:inbound-rec", "")
			require.Equal(t, tc.wantCode, rec.Code, "body: %s", rec.Body.String())

			wantExtRef, keyErr := messaging.ThreadConversationExternalRef(f.project.ID, "discord:chan:inbound-rec")
			require.NoError(t, keyErr)
			conv, convErr := f.store.GetConversationByExternalRef(context.Background(), "discord", wantExtRef)
			require.NoError(t, convErr)
			require.NotNil(t, conv)
			require.NotEmpty(t, conv.ID)

			entries := messageLogEntries(t, buf)
			recs := messageRecords(t, entries)
			require.Len(t, recs, 1, "%v", entries)
			assert.Equal(t, "message handed to delivery", recs[0]["msg"])
			assert.Equal(t, "agent:"+f.agent.Slug, recs[0][logging.AttrRecipient])
			assert.Equal(t, f.agent.ID, recs[0][logging.AttrRecipientID])
			assert.Equal(t, conv.ID, recs[0]["conversation_id"])
			assert.Equal(t, "records inbound", recs[0]["message_content"])
			if tc.dispErr == nil {
				delivered := findMessageLogEntry(t, entries, "inbound broker message delivered")
				assert.Equal(t, logging.LogKindEvent, delivered[logging.AttrLogKind])
			}
		})
	}
}

// chatV2RecordEnv sets up a project owner and returns a send helper for
// web chat v2 (sendAgentRouted) on the project's topic.
func chatV2RecordEnv(t *testing.T, srv *Server, s store.Store, prefix string) (*store.Project, func(content string, agents []*store.Agent, mentionNames []string)) {
	t.Helper()
	ctx := context.Background()
	seedRoleDefinitions(ctx, s)
	broker := &store.RuntimeBroker{ID: tid(prefix + "-b"), Name: prefix + "-b", Slug: prefix + "-b", Endpoint: "http://localhost:9800", Status: store.BrokerStatusOnline}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	project := &store.Project{ID: tid(prefix + "-p"), Slug: prefix + "-p", Name: prefix + "-p", Created: time.Now()}
	require.NoError(t, s.CreateProject(ctx, project))
	userID := api.NewUUID()
	owner := NewAuthenticatedUser(userID, prefix+"@test.com", "Owner", "member", "cli")
	require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: prefix + "@test.com", DisplayName: "Owner"}))
	ensureHubMembership(ctx, s, userID)
	srv.seedProjectCreatorMembership(ctx, project)
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, project.ID, userID))

	send := func(content string, agents []*store.Agent, mentionNames []string) {
		var mentionResults []messages.MentionResult
		for _, n := range mentionNames {
			mentionResults = append(mentionResults, messages.MentionResult{Slug: n, Status: "delivered"})
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conversations/topic:"+project.ID+"/messages", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), owner))
		rr := httptest.NewRecorder()
		writeChatSendOutcome(rr)(srv.sendAgentRouted(req.Context(), "topic:"+project.ID, project.ID, owner,
			content, "Owner", agents, mentionNames, mentionResults, nil, time.Now(), "", nil, chatSendOptions{}))
	}
	return project, send
}

// chatV2RecordAgent creates an agent on the env's project and broker.
func chatV2RecordAgent(t *testing.T, s store.Store, project *store.Project, prefix, slug, phase string) *store.Agent {
	t.Helper()
	a := &store.Agent{
		ID: tid(slug), Slug: slug, Name: slug, ProjectID: project.ID,
		Phase: phase, RuntimeBrokerID: tid(prefix + "-b"),
	}
	require.NoError(t, s.CreateAgent(context.Background(), a))
	return a
}

// Web chat v2 writes the primary's and each mention's record before the
// migration gate and the dispatch outcome: a migrating primary, a
// migrating mention and failed dispatches each keep exactly one record.
func TestMessageLog_ChatV2_ReincarnatingOrFailed_OneRecord(t *testing.T) {
	t.Run("primary reincarnating", func(t *testing.T) {
		srv, s := testServer(t)
		project, send := chatV2RecordEnv(t, srv, s, "rec-c2p")
		primary := chatV2RecordAgent(t, s, project, "rec-c2p", "rec-c2p-primary", string(state.PhaseProvisioning))
		setReincarnationState(t, s, primary, store.ReincarnationStateProvisioning)
		dispatcher := &brokerMockDispatcher{}
		srv.SetDispatcher(dispatcher)
		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		send("records primary deferred", []*store.Agent{primary}, nil)

		require.Empty(t, dispatcher.getMessages(), "a migrating primary must not be dispatched to")
		entries := messageLogEntries(t, buf)
		require.Len(t, recordsForRecipient(t, entries, "agent:"+primary.Slug), 1, "%v", entries)
	})
	t.Run("mention reincarnating", func(t *testing.T) {
		srv, s := testServer(t)
		project, send := chatV2RecordEnv(t, srv, s, "rec-c2m")
		primary := chatV2RecordAgent(t, s, project, "rec-c2m", "rec-c2m-primary", string(state.PhaseRunning))
		second := chatV2RecordAgent(t, s, project, "rec-c2m", "rec-c2m-second", string(state.PhaseProvisioning))
		setReincarnationState(t, s, second, store.ReincarnationStateProvisioning)
		dispatcher := &brokerMockDispatcher{}
		srv.SetDispatcher(dispatcher)
		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		send("records @rec-c2m-second", []*store.Agent{primary, second}, []string{"rec-c2m-second"})

		for _, d := range dispatcher.getMessages() {
			require.NotEqual(t, second.Slug, d.agentSlug, "a migrating secondary must not be dispatched to")
		}
		entries := messageLogEntries(t, buf)
		require.Len(t, recordsForRecipient(t, entries, "agent:"+primary.Slug), 1, "%v", entries)
		require.Len(t, recordsForRecipient(t, entries, "agent:"+second.Slug), 1, "%v", entries)
	})
	t.Run("dispatch failed", func(t *testing.T) {
		srv, s := testServer(t)
		project, send := chatV2RecordEnv(t, srv, s, "rec-c2f")
		primary := chatV2RecordAgent(t, s, project, "rec-c2f", "rec-c2f-primary", string(state.PhaseRunning))
		second := chatV2RecordAgent(t, s, project, "rec-c2f", "rec-c2f-second", string(state.PhaseRunning))
		srv.SetDispatcher(&recordingDispatcher{returnErr: errors.New("broker refused")})
		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		send("records @rec-c2f-second", []*store.Agent{primary, second}, []string{"rec-c2f-second"})

		entries := messageLogEntries(t, buf)
		require.Len(t, recordsForRecipient(t, entries, "agent:"+primary.Slug), 1, "%v", entries)
		require.Len(t, recordsForRecipient(t, entries, "agent:"+second.Slug), 1, "%v", entries)
	})
}

// The proxy's user delivery still writes one record when write-deny
// refuses to persist a DM to a non-UUID recipient.
func TestMessageLog_DeliverToUser_NotPersisted_OneRecord(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	sender := setupBrokerTestAgent(t, s, projectID, "rec-dtu-sender", "running")
	proxy, buf := newRecordTestProxy(t, s, &brokerMockDispatcher{})

	msg := messages.NewInstruction("agent:"+sender.Slug, "user:alice", "records not persisted")
	msg.SenderID = sender.ID
	msg.RecipientID = "alice" // not a canonical UUID
	proxy.deliverToUser(context.Background(), projectID, "records-topic", msg)

	recs := messageRecords(t, messageLogEntries(t, buf))
	require.Len(t, recs, 1)
	assert.Equal(t, "user message handed to delivery", recs[0]["msg"])
	assert.Equal(t, false, recs[0]["persisted"])
	assert.Equal(t, "records not persisted", recs[0]["message_content"])
}

// Recording a message with no agent writes no message record (ptone/scion#4650).
func TestMessageLog_LogMessageRecord_NilAgent_WritesNothing(t *testing.T) {
	logger, buf := newJSONMessageLogger()
	msg := messages.NewInstruction("user:alice", "agent:missing", "should not be recorded")
	msg.SenderID = tid("nil-agent-sender")

	logMessageRecord(logger, nil, msg)

	assert.Empty(t, messageLogEntries(t, buf))
}

// Direct-to-inbox user notifications (with no agent runtime / broker
// subscriber persisting them) create one message record, like other delivered
// messages (ptone/scion#4650).
func TestMessageLog_UserNotification_DirectInbox_OneRecord(t *testing.T) {
	t.Run("direct inbox without broker", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		userID := api.NewUUID()
		require.NoError(t, env.store.CreateUser(ctx, &store.User{
			ID: userID, Email: "inbox-rec@example.com", DisplayName: "Inbox Rec",
		}))
		env.useUserSubscription(t, userID, "COMPLETED")

		logger, buf := newJSONMessageLogger()
		env.nd.messageLog = logger
		env.nd.Start()
		defer env.nd.Stop()

		env.publishStatus("completed")

		rows := env.settledUserRows(t, userID)
		require.Len(t, rows, 1)
		require.NotEmpty(t, rows[0].ConversationID)

		require.Eventually(t, func() bool {
			return len(messageRecords(t, messageLogEntries(t, buf))) >= 1
		}, 2*time.Second, 20*time.Millisecond, "direct inbox notification wrote no message record")

		recs := messageRecords(t, messageLogEntries(t, buf))
		require.Len(t, recs, 1)
		assert.Equal(t, "agent:"+env.watched.Slug, recs[0][logging.AttrSender])
		assert.Equal(t, env.watched.ID, recs[0][logging.AttrSenderID])
		assert.Equal(t, "user:"+userID, recs[0][logging.AttrRecipient])
		assert.Equal(t, userID, recs[0][logging.AttrRecipientID])
		assert.Equal(t, messages.TypeStateChange, recs[0][logging.AttrMsgType])
		assert.Equal(t, rows[0].Msg, recs[0]["message_content"])
		assert.Equal(t, rows[0].ConversationID, recs[0]["conversation_id"])
		assert.Equal(t, env.project.ID, recs[0]["project_id"])
		assert.Equal(t, env.watched.ID, recs[0]["agent_id"])
	})

	t.Run("federated subscriber under write-deny with broker", func(t *testing.T) {
		env := setupNotificationTest(t)
		// Dot-free non-UUID so the publish topic matches the in-process bus's
		// single-token wildcard subscription (user.*.messages) and exercises
		// deliverToUser's userRecordLogged guard.
		const userID = "fed-rec-user"
		env.useUserSubscription(t, userID, "COMPLETED")
		_ = env.startRealBrokerProxy(t)

		logger, buf := newJSONMessageLogger()
		env.nd.messageLog = logger
		env.nd.brokerProxy.messageLog = logger
		env.nd.Start()
		defer env.nd.Stop()

		env.publishStatus("completed")

		rows := env.settledUserRows(t, userID)
		require.Len(t, rows, 1)

		require.Eventually(t, func() bool {
			return len(messageRecords(t, messageLogEntries(t, buf))) >= 1
		}, 2*time.Second, 20*time.Millisecond, "federated inbox notification wrote no message record")
		require.Never(t, func() bool {
			return len(messageRecords(t, messageLogEntries(t, buf))) > 1
		}, 200*time.Millisecond, 20*time.Millisecond, "duplicate message record written for federated inbox notification")

		recs := messageRecords(t, messageLogEntries(t, buf))
		require.Len(t, recs, 1)
		assert.Equal(t, "agent:"+env.watched.Slug, recs[0][logging.AttrSender])
		assert.Equal(t, "user:"+userID, recs[0][logging.AttrRecipient])
		assert.Equal(t, rows[0].Msg, recs[0]["message_content"])
	})

	t.Run("broker publish failure fallback to inbox", func(t *testing.T) {
		env := setupNotificationTest(t)
		userID := api.NewUUID()
		env.useUserSubscription(t, userID, "COMPLETED")
		bus := env.startRealBrokerProxy(t)
		require.NoError(t, bus.Close())

		logger, buf := newJSONMessageLogger()
		env.nd.messageLog = logger
		env.nd.brokerProxy.messageLog = logger
		env.nd.Start()
		defer env.nd.Stop()

		env.publishStatus("completed")

		rows := env.settledUserRows(t, userID)
		require.Len(t, rows, 1)

		require.Eventually(t, func() bool {
			return len(messageRecords(t, messageLogEntries(t, buf))) >= 1
		}, 2*time.Second, 20*time.Millisecond, "fallback inbox notification wrote no message record")

		recs := messageRecords(t, messageLogEntries(t, buf))
		require.Len(t, recs, 1)
		assert.Equal(t, "user:"+userID, recs[0][logging.AttrRecipient])
		assert.Equal(t, rows[0].Msg, recs[0]["message_content"])
	})
}

// Refused (4xx) agent message requests must not log "message received for
// delivery" or write a message record; they log a refusal instead
// (ptone/scion#4650).
func TestMessageLog_HandleAgentMessage_Refused_LogsRefusalNotReceived(t *testing.T) {
	assertRefusedOnly := func(t *testing.T, buf *syncBuffer, wantCode int, wantRecipient string) {
		t.Helper()
		entries := messageLogEntries(t, buf)
		for _, e := range entries {
			assert.NotEqual(t, "message received for delivery", e["msg"],
				"refused request must not log 'message received for delivery': %v", entries)
		}
		assert.Empty(t, messageRecords(t, entries),
			"refused request must write no message record: %v", entries)
		refusal := findMessageLogEntry(t, entries, "agent message request refused")
		assert.Equal(t, logging.LogKindEvent, refusal[logging.AttrLogKind])
		assert.EqualValues(t, wantCode, refusal["status"])
		assert.NotContains(t, refusal, "message_content", "refusal log must not carry message body")
		if wantRecipient != "" {
			assert.Equal(t, wantRecipient, refusal[logging.AttrRecipient])
		}
	}

	t.Run("agent DM authorization denied", func(t *testing.T) {
		srv, s, _, sender, target, _, _, _ := paritySetup(t)
		target.MessageMode = "none"
		require.NoError(t, s.UpdateAgent(context.Background(), target))

		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		rr := sendViaStructured(t, srv, sender, target, "secret refused body")
		require.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())

		assertRefusedOnly(t, buf, http.StatusForbidden, "agent:"+target.Slug)
	})

	t.Run("agent DM target stopped", func(t *testing.T) {
		srv, s, _, sender, target, _, _, _ := paritySetup(t)
		target.Phase = string(state.PhaseStopped)
		require.NoError(t, s.UpdateAgent(context.Background(), target))
		require.NoError(t, s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		rr := sendViaStructured(t, srv, sender, target, "stopped target body")
		require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())

		assertRefusedOnly(t, buf, http.StatusConflict, "agent:"+target.Slug)
	})

	t.Run("missing caller-supplied conversation_id", func(t *testing.T) {
		srv, _, _, sender, target, _, _, _ := paritySetup(t)
		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		sm := &messages.StructuredMessage{
			Version:        messages.Version,
			Timestamp:      time.Now().UTC().Format(time.RFC3339),
			Type:           messages.TypeInstruction,
			Sender:         "agent:" + sender.Slug,
			SenderID:       sender.ID,
			Recipient:      "agent:" + target.Slug,
			RecipientID:    target.ID,
			Msg:            "bad conv body",
			ConversationID: api.NewUUID(),
		}
		reqBody, err := json.Marshal(MessageRequest{StructuredMessage: sm})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+target.ID+"/message", bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(), &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: sender.ID},
			ProjectID: sender.ProjectID,
			Ancestry:  sender.Ancestry,
		}}))
		rr := httptest.NewRecorder()
		srv.handleAgentMessage(rr, req, target.ID)
		require.Equal(t, http.StatusBadRequest, rr.Code, "body: %s", rr.Body.String())

		assertRefusedOnly(t, buf, http.StatusBadRequest, "agent:"+target.Slug)
	})

	t.Run("user send to stopped agent without wake", func(t *testing.T) {
		srv, s, _, _, target, _, _, _ := paritySetup(t)
		target.Phase = string(state.PhaseStopped)
		require.NoError(t, s.UpdateAgent(context.Background(), target))
		require.NoError(t, s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		reqBody, err := json.Marshal(MessageRequest{Message: "user stopped body"})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+target.ID+"/message", bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(),
			NewAuthenticatedUser(DevUserID, "dev@example.com", "Dev", "admin", "cli")))
		rr := httptest.NewRecorder()
		srv.handleAgentMessage(rr, req, target.ID)
		require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())

		assertRefusedOnly(t, buf, http.StatusConflict, "agent:"+target.Slug)
	})

	t.Run("empty message validation error", func(t *testing.T) {
		srv, _, _, _, target, _, _, _ := paritySetup(t)
		logger, buf := newJSONMessageLogger()
		srv.SetMessageLogger(logger)

		reqBody, err := json.Marshal(MessageRequest{})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+target.ID+"/message", bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(),
			NewAuthenticatedUser(DevUserID, "dev@example.com", "Dev", "admin", "cli")))
		rr := httptest.NewRecorder()
		srv.handleAgentMessage(rr, req, target.ID)
		require.Equal(t, http.StatusBadRequest, rr.Code, "body: %s", rr.Body.String())

		assertRefusedOnly(t, buf, http.StatusBadRequest, "")
	})
}
