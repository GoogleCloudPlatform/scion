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

package teams

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBroker_Configure_Phase1(t *testing.T) {
	broker := NewBroker(slog.Default())

	err := broker.Configure(map[string]string{
		"app_id":         "test-app-id",
		"app_secret":     "test-secret",
		"tenant_id":      "test-tenant",
		"listen_address": ":4000",
		"db_path":        filepath.Join(t.TempDir(), "test.db"),
	})

	require.NoError(t, err)
	assert.Equal(t, 1, broker.phase)
	assert.NotNil(t, broker.tokenProvider)
	assert.NotNil(t, broker.jwtValidator)
	assert.NotNil(t, broker.store)
	assert.False(t, broker.configured)
	assert.Equal(t, "test-app-id", broker.config.AppID)
	assert.Equal(t, ":4000", broker.config.ListenAddress)
	t.Cleanup(func() { broker.Close() })
}

func TestBroker_Configure_Phase2(t *testing.T) {
	broker := NewBroker(slog.Default())

	// Phase 1.
	err := broker.Configure(map[string]string{
		"app_id":     "test-app-id",
		"app_secret": "test-secret",
		"tenant_id":  "test-tenant",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	require.NoError(t, err)
	assert.Equal(t, 1, broker.phase)

	// Phase 2.
	err = broker.Configure(map[string]string{
		"hub_url":   "http://localhost:8080",
		"hmac_key":  "dGVzdC1rZXk=",
		"broker_id": "teams-broker-1",
	})
	require.NoError(t, err)
	assert.Equal(t, 2, broker.phase)
	assert.True(t, broker.configured)
	assert.NotNil(t, broker.hubClient)
	t.Cleanup(func() { broker.Close() })
}

func TestBroker_Configure_BothPhasesAtOnce(t *testing.T) {
	broker := NewBroker(slog.Default())

	err := broker.Configure(map[string]string{
		"app_id":     "test-app-id",
		"app_secret": "test-secret",
		"tenant_id":  "test-tenant",
		"hub_url":    "http://localhost:8080",
		"hmac_key":   "dGVzdC1rZXk=",
		"broker_id":  "teams-broker-1",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	require.NoError(t, err)
	assert.Equal(t, 2, broker.phase)
	assert.True(t, broker.configured)
	t.Cleanup(func() { broker.Close() })
}

func TestBroker_Configure_MissingPhase1(t *testing.T) {
	broker := NewBroker(slog.Default())

	// Try phase 2 without phase 1 — should not fail but should not reach phase 2.
	err := broker.Configure(map[string]string{
		"hub_url":   "http://localhost:8080",
		"hmac_key":  "dGVzdC1rZXk=",
		"broker_id": "teams-broker-1",
	})
	require.NoError(t, err) // No error, just doesn't advance.
	assert.Equal(t, 0, broker.phase)
	assert.False(t, broker.configured)
}

func TestBroker_Configure_Defaults(t *testing.T) {
	broker := NewBroker(slog.Default())

	err := broker.Configure(map[string]string{
		"app_id":     "id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	require.NoError(t, err)

	assert.Equal(t, ":3978", broker.config.ListenAddress)
	assert.True(t, broker.config.MentionRouting)
	t.Cleanup(func() { broker.Close() })
}

func TestBroker_Configure_MentionRoutingDisable(t *testing.T) {
	broker := NewBroker(slog.Default())

	err := broker.Configure(map[string]string{
		"app_id":          "id",
		"app_secret":      "secret",
		"tenant_id":       "tenant",
		"mention_routing": "false",
		"db_path":         filepath.Join(t.TempDir(), "test.db"),
	})
	require.NoError(t, err)
	assert.False(t, broker.config.MentionRouting)
	t.Cleanup(func() { broker.Close() })
}

func TestBroker_GetInfo(t *testing.T) {
	broker := NewBroker(slog.Default())

	info, err := broker.GetInfo()
	require.NoError(t, err)
	assert.Equal(t, "teams", info.Name)
	assert.Equal(t, "teams", info.ChannelID)
	assert.Contains(t, info.Capabilities, "inbound")
}

func TestBroker_HealthCheck_Unconfigured(t *testing.T) {
	broker := NewBroker(slog.Default())

	health, err := broker.HealthCheck()
	require.NoError(t, err)
	assert.Equal(t, "unhealthy", health.Status)
	assert.Contains(t, health.Message, "not fully configured")
}

func TestBroker_HealthCheck_ConfiguredNoServer(t *testing.T) {
	broker := NewBroker(slog.Default())
	broker.Configure(map[string]string{
		"app_id":     "id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"hub_url":    "http://hub",
		"hmac_key":   "key",
		"broker_id":  "broker",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	t.Cleanup(func() { broker.Close() })

	health, err := broker.HealthCheck()
	require.NoError(t, err)
	assert.Equal(t, "degraded", health.Status)
}

func TestBroker_Subscribe_RequiresConfig(t *testing.T) {
	broker := NewBroker(slog.Default())

	err := broker.Subscribe(">")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}

func TestBroker_HandleActivity_Message(t *testing.T) {
	broker := NewBroker(slog.Default())
	broker.Configure(map[string]string{
		"app_id":     "bot-id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	t.Cleanup(func() { broker.Close() })

	activity := &Activity{
		Type:      "message",
		ID:        "act-1",
		Text:      "hello",
		From:      ChannelAccount{ID: "user-1", Name: "User"},
		Recipient: ChannelAccount{ID: "bot-id", Name: "Bot"},
		Conversation: ConversationAccount{
			ID:       "conv-1",
			TenantID: "tenant-1",
		},
		ServiceURL: "https://smba.trafficmanager.net/amer/",
	}

	resp, err := broker.HandleActivity(context.Background(), activity)
	require.NoError(t, err)
	assert.Nil(t, resp) // message type returns nil InvokeResponse

	// Verify conversation ref was stored via the store.
	ref, err := broker.store.GetConversationReference(context.Background(), "conv-1")
	require.NoError(t, err)
	require.NotNil(t, ref)
	assert.Equal(t, "https://smba.trafficmanager.net/amer/", ref.ServiceURL)
}

func TestBroker_HandleActivity_SkipsSelf(t *testing.T) {
	broker := NewBroker(slog.Default())
	broker.Configure(map[string]string{
		"app_id":     "bot-id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	t.Cleanup(func() { broker.Close() })

	// Message from the bot itself should be skipped.
	activity := &Activity{
		Type:         "message",
		ID:           "act-self",
		Text:         "I said this",
		From:         ChannelAccount{ID: "bot-id", Name: "Bot"},
		Conversation: ConversationAccount{ID: "conv-1"},
	}

	resp, err := broker.HandleActivity(context.Background(), activity)
	require.NoError(t, err)
	assert.Nil(t, resp)
}

func TestBroker_HandleActivity_ConversationUpdate(t *testing.T) {
	broker := NewBroker(slog.Default())

	activity := &Activity{
		Type:         "conversationUpdate",
		ID:           "act-cu",
		Conversation: ConversationAccount{ID: "conv-2"},
		MembersAdded: []ChannelAccount{
			{ID: "new-user", Name: "NewUser"},
		},
	}

	resp, err := broker.HandleActivity(context.Background(), activity)
	require.NoError(t, err)
	assert.Nil(t, resp)
}

func TestBroker_HandleActivity_Invoke(t *testing.T) {
	broker := NewBroker(slog.Default())

	activity := &Activity{
		Type:         "invoke",
		ID:           "act-inv",
		Name:         "composeExtension/query",
		Conversation: ConversationAccount{ID: "conv-3"},
	}

	resp, err := broker.HandleActivity(context.Background(), activity)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, 200, resp.Status)
}

func TestBroker_Close(t *testing.T) {
	broker := NewBroker(slog.Default())

	err := broker.Close()
	require.NoError(t, err)
}

func TestBroker_Publish_EchoPrevention(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:test",
		Msg:     "echo message",
		Type:    messages.TypeInstruction,
		Metadata: map[string]string{
			OriginMarkerKey: OriginMarkerValue,
		},
	}

	err := broker.Publish(context.Background(), "project.agent.event", msg)
	require.NoError(t, err)
	// Message should be silently dropped — no error.
}

func TestBroker_Publish_NilMessage(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	err := broker.Publish(context.Background(), "project.agent.event", nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "nil")
}

func TestBroker_Publish_ChannelFilter(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	// Message for a different channel should be silently dropped.
	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:test",
		Msg:     "hello",
		Type:    messages.TypeInstruction,
		Channel: "discord", // Not "teams".
	}

	err := broker.Publish(context.Background(), "project.agent.event", msg)
	require.NoError(t, err)
}

func TestBroker_Publish_MetadataConversationTarget(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	// Store a conversation reference with a valid service URL.
	ctx := context.Background()
	require.NoError(t, broker.store.UpsertConversationReference(ctx, &ConversationReference{
		ConversationID: "conv-target",
		ServiceURL:     "https://smba.trafficmanager.net/amer/",
		UpdatedAt:      time.Now(),
	}))

	// The message targets a specific conversation via metadata.
	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:test",
		Msg:     "targeted message",
		Type:    messages.TypeInstruction,
		Metadata: map[string]string{
			"teams_conversation_id": "conv-target",
			"teams_service_url":     "https://smba.trafficmanager.net/amer/",
		},
	}

	// The actual send will fail (no real API), but routing should work
	// and the origin marker should be set.
	_ = broker.Publish(context.Background(), "project.agent.event", msg)
	assert.Equal(t, OriginMarkerValue, msg.Metadata[OriginMarkerKey])
}

func TestBroker_Publish_ChannelLinkBroadcast(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	ctx := context.Background()

	// Add a channel link via the store.
	require.NoError(t, broker.AddChannelLink(&ChannelLink{
		ConversationID: "linked-conv",
		ProjectID:      "test-project",
		ProjectSlug:    "test-project",
		Active:         true,
		LinkedAt:       time.Now(),
	}))

	// Add conversation ref for the linked conversation.
	require.NoError(t, broker.store.UpsertConversationReference(ctx, &ConversationReference{
		ConversationID: "linked-conv",
		ServiceURL:     "https://smba.trafficmanager.net/amer/",
		UpdatedAt:      time.Now(),
	}))

	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:deploy-bot",
		Msg:     "broadcast message",
		Type:    messages.TypeInstruction,
	}

	// Publish should attempt to send to the linked conversation.
	// This will fail because the API server isn't real, but the routing should work.
	_ = broker.Publish(context.Background(), "test-project.deploy-bot.event", msg)
	assert.Equal(t, OriginMarkerValue, msg.Metadata[OriginMarkerKey])
}

func TestBroker_Publish_ConversationContextRouting(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	ctx := context.Background()

	// Set a conversation context via the store.
	require.NoError(t, broker.SetConversationContext(&ConversationContext{
		TeamsUserID:        "user-1",
		ProjectID:          "myproject",
		AgentSlug:          "builder",
		LastConversationID: "ctx-conv",
		LastActivityID:     "ctx-act",
		LastMessageAt:      time.Now(),
	}))

	// Add conversation ref.
	require.NoError(t, broker.store.UpsertConversationReference(ctx, &ConversationReference{
		ConversationID: "ctx-conv",
		ServiceURL:     "https://smba.trafficmanager.net/amer/",
		UpdatedAt:      time.Now(),
	}))

	msg := &messages.StructuredMessage{
		Version:     messages.Version,
		Sender:      "agent:builder",
		Recipient:   "user-1",
		RecipientID: "user-1",
		Msg:         "context routed",
		Type:        messages.TypeInstruction,
	}

	_ = broker.Publish(context.Background(), "myproject.builder.event", msg)
	assert.Equal(t, OriginMarkerValue, msg.Metadata[OriginMarkerKey])
}

func TestBroker_Publish_NoTargetDrops(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:orphan",
		Msg:     "no target",
		Type:    messages.TypeInstruction,
	}

	// No conversation refs, no channel links, no context -> message dropped.
	err := broker.Publish(context.Background(), "unknown.orphan.event", msg)
	require.NoError(t, err) // No error, just silently dropped.
}

func TestBroker_HandleActivity_EchoPrevention(t *testing.T) {
	broker := NewBroker(slog.Default())
	broker.Configure(map[string]string{
		"app_id":     "bot-id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	t.Cleanup(func() { broker.Close() })

	// Simulate an inbound message from the bot itself (self-ID check).
	activity := &Activity{
		Type:         "message",
		ID:           "act-echo",
		Text:         "echoed message",
		From:         ChannelAccount{ID: "bot-id", Name: "Bot"},
		Conversation: ConversationAccount{ID: "conv-echo"},
	}

	resp, err := broker.HandleActivity(context.Background(), activity)
	require.NoError(t, err)
	assert.Nil(t, resp)
}

func TestBroker_ParsePublishTopic(t *testing.T) {
	tests := []struct {
		topic     string
		projectID string
		agentSlug string
	}{
		{"myproject.agent1.event", "myproject", "agent1"},
		{"scion.project.proj-1.agent.dev-1.messages", "proj-1", "dev-1"},
		{"scion.project.proj-1.user.u-1.messages", "proj-1", ""},
		{"scion.project.proj-1.broadcast", "proj-1", ""},
		{"project.agent", "project", "agent"},
		{"project", "project", ""},
		{"", "", ""},
	}

	for _, tt := range tests {
		pID, aSlug := parsePublishTopic(tt.topic)
		assert.Equal(t, tt.projectID, pID, "projectID for topic %q", tt.topic)
		assert.Equal(t, tt.agentSlug, aSlug, "agentSlug for topic %q", tt.topic)
	}
}

func TestBroker_AddChannelLink(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	require.NoError(t, broker.AddChannelLink(&ChannelLink{
		ConversationID: "conv-1",
		ProjectID:      "proj-1",
		Active:         true,
		LinkedAt:       time.Now(),
	}))

	link, err := broker.store.GetChannelLink(context.Background(), "conv-1")
	require.NoError(t, err)
	require.NotNil(t, link)
	assert.Equal(t, "proj-1", link.ProjectID)
}

func TestBroker_SetConversationContext(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	require.NoError(t, broker.SetConversationContext(&ConversationContext{
		TeamsUserID:        "u1",
		ProjectID:          "p1",
		AgentSlug:          "a1",
		LastConversationID: "conv-1",
		LastMessageAt:      time.Now(),
	}))

	cc, err := broker.store.GetConversationContext(context.Background(), "u1", "p1", "a1")
	require.NoError(t, err)
	require.NotNil(t, cc)
	assert.Equal(t, "conv-1", cc.LastConversationID)
}

// configureBrokerForPublish is a test helper that configures a broker with
// Phase 1 and Phase 2 settings so Publish() can be called.
func configureBrokerForPublish(t *testing.T, broker *TeamsBroker) {
	t.Helper()

	err := broker.Configure(map[string]string{
		"app_id":     "bot-id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"hub_url":    "http://localhost:8080",
		"hmac_key":   "dGVzdC1rZXk=",
		"broker_id":  "teams-broker-1",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	require.NoError(t, err)
	require.NotNil(t, broker.sendQueue)
	require.NotNil(t, broker.store)
	t.Cleanup(func() { broker.Close() })
}

// configureBrokerWithAPI sets up a broker whose Sender points at apiServer
// for outbound calls, so Publish actually sends through the SendQueue.
func configureBrokerWithAPI(t *testing.T, broker *TeamsBroker, apiServerURL string) {
	t.Helper()

	// Phase 1 + Phase 2 configure.
	configureBrokerForPublish(t, broker)

	// Point the token provider at a fake token endpoint.
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(tokenResponse{AccessToken: "test-token", ExpiresIn: 3600})
	}))
	t.Cleanup(tokenServer.Close)

	broker.mu.Lock()
	broker.tokenProvider.tokenEndpoint = tokenServer.URL
	broker.tokenProvider.httpClient = tokenServer.Client()
	// Replace the send queue with one that uses short delays for testing.
	broker.sendQueue.Close()
	broker.sender.httpClient = http.DefaultClient // uses apiServer URL directly
	broker.sendQueue = NewSendQueue(broker.sender, 100, 1*time.Millisecond, slog.Default())
	broker.mu.Unlock()
}

func TestBroker_Publish_MultiTargetReplyToIDs(t *testing.T) {
	// C1 + R6: Verify that each target gets the correct replyToID when
	// publishing to multiple targets with different replyToID values.
	// Run with -race to confirm no data race.

	var mu sync.Mutex
	received := make(map[string]string) // conversationID -> replyToID

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var act Activity
		json.NewDecoder(r.Body).Decode(&act)
		mu.Lock()
		received[act.Conversation.ID] = act.ReplyToID
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ActivityResponse{ID: "resp-" + act.ReplyToID})
	}))
	defer apiServer.Close()

	broker := NewBroker(slog.Default())
	configureBrokerWithAPI(t, broker, apiServer.URL)

	ctx := context.Background()

	// Set up two conversations with conversation references via the store.
	require.NoError(t, broker.store.UpsertConversationReference(ctx, &ConversationReference{
		ConversationID: "conv-A",
		ServiceURL:     apiServer.URL,
		UpdatedAt:      time.Now(),
	}))
	require.NoError(t, broker.store.UpsertConversationReference(ctx, &ConversationReference{
		ConversationID: "conv-B",
		ServiceURL:     apiServer.URL,
		UpdatedAt:      time.Now(),
	}))
	// Link both conversations to the same project.
	require.NoError(t, broker.store.CreateChannelLink(ctx, &ChannelLink{
		ConversationID: "conv-A",
		ProjectID:      "multi-proj",
		Active:         true,
		LinkedAt:       time.Now(),
	}))
	require.NoError(t, broker.store.CreateChannelLink(ctx, &ChannelLink{
		ConversationID: "conv-B",
		ProjectID:      "multi-proj",
		Active:         true,
		LinkedAt:       time.Now(),
	}))

	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:test",
		Msg:     "broadcast",
		Type:    messages.TypeInstruction,
	}

	err := broker.Publish(context.Background(), "multi-proj.test.event", msg)
	require.NoError(t, err)

	// Channel link targets don't set replyToID, so both should be empty.
	// The key test is that the race detector doesn't fire.
	broker.mu.Lock()
	sq := broker.sendQueue
	broker.mu.Unlock()
	sq.Close() // wait for all workers to finish
}

func TestBroker_Close_Idempotent(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	// First close should succeed.
	err := broker.Close()
	require.NoError(t, err)

	// Second close should also succeed (idempotent).
	err = broker.Close()
	require.NoError(t, err)
}

func TestBroker_Close_Unconfigured(t *testing.T) {
	// Close() on a freshly created broker should be safe.
	broker := NewBroker(slog.Default())
	err := broker.Close()
	require.NoError(t, err)

	// Double-close on unconfigured broker.
	err = broker.Close()
	require.NoError(t, err)
}

func TestBroker_Publish_NotPrimary(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	// Manually set up a publish lock to simulate HA mode (postgres).
	// The lock is NOT active (no Tick called), so Publish should refuse.
	locker := &fakeLocker{acquireResult: false}
	lock := NewPublishLockLoop(locker, 0x5C10000A, slog.Default())
	broker.mu.Lock()
	broker.publishLock = lock
	broker.mu.Unlock()

	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:test",
		Msg:     "should fail",
		Type:    messages.TypeInstruction,
	}

	err := broker.Publish(context.Background(), "project.agent.event", msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not primary instance")
}

func TestBroker_DetailedHealth_Unconfigured(t *testing.T) {
	broker := NewBroker(slog.Default())
	status := broker.DetailedHealth()
	assert.False(t, status.Configured)
	assert.False(t, status.WebhookActive)
	assert.False(t, status.StoreReady)
	assert.Equal(t, "disabled", status.PublishLock)
	assert.Equal(t, 0, status.QueueDepth)
}

func TestBroker_DetailedHealth_Configured(t *testing.T) {
	broker := NewBroker(slog.Default())
	configureBrokerForPublish(t, broker)

	status := broker.DetailedHealth()
	assert.True(t, status.Configured)
	assert.True(t, status.StoreReady)
	assert.Equal(t, 0, status.QueueDepth)
}

func TestBroker_Publish_ThreadIDRouting(t *testing.T) {
	// R6: Verify Priority 1 routing — ThreadID match finds the conversation.

	var receivedPath string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ActivityResponse{ID: "thread-act"})
	}))
	defer apiServer.Close()

	broker := NewBroker(slog.Default())
	configureBrokerWithAPI(t, broker, apiServer.URL)

	ctx := context.Background()

	// Store a conversation reference that matches a thread ID.
	require.NoError(t, broker.store.UpsertConversationReference(ctx, &ConversationReference{
		ConversationID: "thread-123",
		ServiceURL:     apiServer.URL,
		UpdatedAt:      time.Now(),
	}))

	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "agent:builder",
		Msg:     "thread routed",
		Type:    messages.TypeInstruction,
		Conversation: &messages.Conversation{
			Surface:     "teams",
			ExternalRef: "thread-123",
			Kind:        "group",
		},
	}

	err := broker.Publish(context.Background(), "proj.builder.event", msg)
	require.NoError(t, err)

	broker.mu.Lock()
	sq := broker.sendQueue
	broker.mu.Unlock()
	sq.Close()

	assert.Contains(t, receivedPath, "thread-123")
}

func TestBroker_HandleMessage_CanonicalTopic(t *testing.T) {
	// Verify that inbound messages are delivered with the canonical topic
	// format: scion.project.<projectId>.agent.<agentSlug>.messages

	var receivedTopic string
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload inboundPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		receivedTopic = payload.Topic
		w.WriteHeader(http.StatusOK)
	}))
	defer hubServer.Close()

	broker := NewBroker(slog.Default())
	broker.Configure(map[string]string{
		"app_id":     "bot-id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"hub_url":    hubServer.URL,
		"hmac_key":   "dGVzdC1rZXk=",
		"broker_id":  "teams-broker-1",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	t.Cleanup(func() { broker.Close() })

	ctx := context.Background()

	// Create a channel link with a default agent.
	require.NoError(t, broker.store.CreateChannelLink(ctx, &ChannelLink{
		ConversationID: "conv-topic",
		ProjectID:      "proj-42",
		ProjectSlug:    "my-project",
		DefaultAgent:   "my-agent",
		LinkedAt:       time.Now(),
		Active:         true,
	}))
	require.NoError(t, broker.store.CreateUserMapping(ctx, &TeamsUserMapping{
		TeamsUserID: "aad-1",
		ScionUserID: "scion-aad-1",
		ScionEmail:  "aad-1@example.com",
		LinkedAt:    time.Now(),
	}))

	activity := &Activity{
		Type: "message",
		ID:   "act-topic",
		Text: "Hello there!",
		From: ChannelAccount{ID: "user-1", Name: "User", AadObjectID: "aad-1"},
		Conversation: ConversationAccount{
			ID: "conv-topic",
		},
		ServiceURL: "https://smba.trafficmanager.net/test/",
	}

	_, err := broker.HandleActivity(ctx, activity)
	require.NoError(t, err)

	assert.Equal(t, "scion.project.proj-42.agent.my-agent.messages", receivedTopic)
}

func TestBroker_HandleMessage_ThreadSuffix(t *testing.T) {
	// Verify that thread-based conversation IDs (with ;messageid= suffix) are
	// correctly matched to channel links stored by the base conversation ID.

	var receivedTopic string
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload inboundPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		receivedTopic = payload.Topic
		w.WriteHeader(http.StatusOK)
	}))
	defer hubServer.Close()

	broker := NewBroker(slog.Default())
	broker.Configure(map[string]string{
		"app_id":     "bot-id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"hub_url":    hubServer.URL,
		"hmac_key":   "dGVzdC1rZXk=",
		"broker_id":  "teams-broker-1",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	t.Cleanup(func() { broker.Close() })

	ctx := context.Background()

	// Channel link stored by base conversation ID (no thread suffix).
	baseConvID := "19:e4e1805b28e142ce9ee9be354816a319@thread.tacv2"
	require.NoError(t, broker.store.CreateChannelLink(ctx, &ChannelLink{
		ConversationID: baseConvID,
		ProjectID:      "proj-thread",
		ProjectSlug:    "thread-project",
		DefaultAgent:   "thread-agent",
		LinkedAt:       time.Now(),
		Active:         true,
	}))
	require.NoError(t, broker.store.CreateUserMapping(ctx, &TeamsUserMapping{
		TeamsUserID: "aad-2",
		ScionUserID: "scion-aad-2",
		ScionEmail:  "aad-2@example.com",
		LinkedAt:    time.Now(),
	}))

	// Inbound activity with thread suffix on conversation ID.
	activity := &Activity{
		Type: "message",
		ID:   "act-thread",
		Text: "A reply in the thread.",
		From: ChannelAccount{ID: "user-2", Name: "User2", AadObjectID: "aad-2"},
		Conversation: ConversationAccount{
			ID: baseConvID + ";messageid=1786491412694",
		},
		ServiceURL: "https://smba.trafficmanager.net/test/",
	}

	_, err := broker.HandleActivity(ctx, activity)
	require.NoError(t, err)

	assert.Equal(t, "scion.project.proj-thread.agent.thread-agent.messages", receivedTopic)
}

func TestBroker_HandleMessage_NoChannelLink(t *testing.T) {
	// Verify that messages without a channel link are dropped with a warning,
	// not delivered with a wrong topic.

	hubCalled := false
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer hubServer.Close()

	broker := NewBroker(slog.Default())
	broker.Configure(map[string]string{
		"app_id":     "bot-id",
		"app_secret": "secret",
		"tenant_id":  "tenant",
		"hub_url":    hubServer.URL,
		"hmac_key":   "dGVzdC1rZXk=",
		"broker_id":  "teams-broker-1",
		"db_path":    filepath.Join(t.TempDir(), "test.db"),
	})
	t.Cleanup(func() { broker.Close() })

	activity := &Activity{
		Type: "message",
		ID:   "act-nolink",
		Text: "orphan message",
		From: ChannelAccount{ID: "user-3", Name: "User3"},
		Conversation: ConversationAccount{
			ID: "conv-unknown",
		},
		ServiceURL: "https://smba.trafficmanager.net/test/",
	}

	_, err := broker.HandleActivity(context.Background(), activity)
	require.NoError(t, err)
	assert.False(t, hubCalled, "hub should not be called when no channel link exists")
}

// linkDefaultAgentChannel links testActivity's conversation to proj-1 with
// dev-1 as the default agent.
func linkDefaultAgentChannel(t *testing.T, broker *TeamsBroker) {
	t.Helper()
	require.NoError(t, broker.store.CreateChannelLink(context.Background(), &ChannelLink{
		ConversationID: "conv-1",
		ProjectID:      "proj-1",
		ProjectSlug:    "test-project",
		DefaultAgent:   "dev-1",
		LinkedAt:       time.Now(),
		Active:         true,
	}))
}

func TestBroker_HandleMessage_DeliversAsLinkedUser(t *testing.T) {
	var payload inboundPayload
	broker, ms := testBrokerWithStore(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/broker/inbound", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		w.WriteHeader(http.StatusOK)
	})
	linkTestUser(t, broker)
	linkDefaultAgentChannel(t, broker)

	err := broker.handleMessage(context.Background(), testActivity("Please take a look"))
	require.NoError(t, err)

	require.NotNil(t, payload.Message)
	assert.Equal(t, "scion.project.proj-1.agent.dev-1.messages", payload.Topic)
	assert.Equal(t, "user:user@example.com", payload.Message.Sender)
	assert.Equal(t, "aad-user-1", payload.Message.SenderID)
	assert.Equal(t, "agent:dev-1", payload.Message.Recipient)
	assert.Empty(t, ms.sent, "no reply expected on successful delivery")
}

func TestBroker_HandleMessage_UnlinkedUserGetsRegisterHint(t *testing.T) {
	hubCalled := false
	broker, ms := testBrokerWithStore(t, func(w http.ResponseWriter, r *http.Request) {
		hubCalled = true
		w.WriteHeader(http.StatusOK)
	})
	linkDefaultAgentChannel(t, broker)

	err := broker.handleMessage(context.Background(), testActivity("Please take a look"))
	require.NoError(t, err)

	assert.False(t, hubCalled, "hub should not be called for an unlinked user")
	require.Len(t, ms.sent, 1)
	assert.Contains(t, ms.sent[0].Text, "`register`")
}

func TestBroker_HandleMessage_DeliveryFailureIsReported(t *testing.T) {
	broker, ms := testBrokerWithStore(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":{"code":"internal_error","message":"boom"}}`))
	})
	linkTestUser(t, broker)
	linkDefaultAgentChannel(t, broker)

	err := broker.handleMessage(context.Background(), testActivity("Please take a look"))
	require.Error(t, err)

	require.Len(t, ms.sent, 1)
	assert.Contains(t, ms.sent[0].Text, "could not be delivered")
	assert.Contains(t, ms.sent[0].Text, "dev-1")
}

// mappingErrorStore fails every user mapping lookup.
type mappingErrorStore struct {
	Store
}

func (mappingErrorStore) GetUserMapping(context.Context, string) (*TeamsUserMapping, error) {
	return nil, errors.New("database unavailable")
}

func TestBroker_HandleMessage_LinkLookupErrorRepliesGenerically(t *testing.T) {
	hubCalled := false
	broker, ms := testBrokerWithStore(t, func(w http.ResponseWriter, r *http.Request) {
		hubCalled = true
		w.WriteHeader(http.StatusOK)
	})
	linkDefaultAgentChannel(t, broker)
	broker.store = mappingErrorStore{Store: broker.store}

	err := broker.handleMessage(context.Background(), testActivity("Please take a look"))
	require.NoError(t, err)

	assert.False(t, hubCalled)
	require.Len(t, ms.sent, 1)
	assert.Equal(t, linkCheckFailedText, ms.sent[0].Text)
}

func TestCommands_LinkLookupErrorRepliesGenerically(t *testing.T) {
	hubCalled := false
	broker, ms := testBrokerWithStore(t, func(w http.ResponseWriter, r *http.Request) {
		hubCalled = true
		w.WriteHeader(http.StatusOK)
	})
	linkTestChannel(t, broker)
	broker.store = mappingErrorStore{Store: broker.store}

	handled, err := broker.commandHandler.Handle(context.Background(), testActivity("agents"))
	assert.True(t, handled)
	assert.NoError(t, err)
	assert.False(t, hubCalled)
	require.Len(t, ms.sent, 1)
	assert.Equal(t, linkCheckFailedText, ms.sent[0].Text)
}

// newAskUserBroker returns a broker with conv-1 linked to proj-1 and a
// function returning the activities sent to Teams. wrap, when non-nil,
// wraps the broker's store.
func newAskUserBroker(t *testing.T, wrap func(Store) Store) (*TeamsBroker, func() []Activity) {
	t.Helper()
	var mu sync.Mutex
	var sent []Activity
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a Activity
		if err := json.NewDecoder(r.Body).Decode(&a); err == nil {
			mu.Lock()
			sent = append(sent, a)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ActivityResponse{ID: "sent-1"})
	}))
	t.Cleanup(apiServer.Close)

	broker := NewBroker(slog.Default())
	configureBrokerWithAPI(t, broker, apiServer.URL)
	ctx := context.Background()
	require.NoError(t, broker.AddChannelLink(&ChannelLink{
		ConversationID: "conv-1",
		ProjectID:      "proj-1",
		ProjectSlug:    "test-project",
		Active:         true,
		LinkedAt:       time.Now(),
	}))
	require.NoError(t, broker.store.UpsertConversationReference(ctx, &ConversationReference{
		ConversationID: "conv-1",
		ServiceURL:     apiServer.URL,
		UpdatedAt:      time.Now(),
	}))
	if wrap != nil {
		broker.mu.Lock()
		broker.store = wrap(broker.store)
		broker.mu.Unlock()
	}
	return broker, func() []Activity {
		mu.Lock()
		defer mu.Unlock()
		return append([]Activity(nil), sent...)
	}
}

// publishAskUser publishes an ask-user message from agent dev-1 in proj-1
// and waits until want activities have been sent in total.
func publishAskUser(t *testing.T, broker *TeamsBroker, sent func() []Activity, msg *messages.StructuredMessage, want int) []Activity {
	t.Helper()
	require.NoError(t, broker.Publish(context.Background(), projectkeys.AgentTopic("proj-1", "dev-1"), msg))
	require.Eventually(t, func() bool { return len(sent()) >= want }, 5*time.Second, 10*time.Millisecond)
	return sent()
}

func askUserMessage(metadata map[string]string) *messages.StructuredMessage {
	return &messages.StructuredMessage{
		Version:  messages.Version,
		Sender:   "agent:dev-1",
		Msg:      "Deploy to production?",
		Type:     messages.TypeInputNeeded,
		Metadata: metadata,
	}
}

// cardOf decodes the Adaptive Card attached to a.
func cardOf(t *testing.T, a Activity) map[string]interface{} {
	t.Helper()
	require.Len(t, a.Attachments, 1)
	raw, err := json.Marshal(a.Attachments[0].Content)
	require.NoError(t, err)
	var card map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &card))
	return card
}

// publishAskUserCard publishes an ask-user message for agent dev-1 in
// proj-1 to a linked conversation and returns the broker and the card sent.
func publishAskUserCard(t *testing.T, metadata map[string]string) (*TeamsBroker, map[string]interface{}) {
	t.Helper()
	broker, sent := newAskUserBroker(t, nil)
	activities := publishAskUser(t, broker, sent, askUserMessage(metadata), 1)
	return broker, cardOf(t, activities[0])
}

func TestBroker_Publish_AskUserStoresPendingRequest(t *testing.T) {
	broker, card := publishAskUserCard(t, map[string]string{
		"request_id": "req-42",
		"choices":    `["Yes","No"]`,
	})

	pending, err := broker.store.GetPendingAskUser(context.Background(), "req-42")
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.Equal(t, "proj-1", pending.ProjectID)
	assert.Equal(t, "dev-1", pending.AgentSlug)
	assert.Equal(t, "conv-1", pending.ConversationID)
	assert.Equal(t, []string{"Yes", "No"}, pending.Choices)
	assert.False(t, pending.Responded)
	assert.WithinDuration(t, time.Now().Add(askUserTTL), pending.ExpiresAt, time.Minute)

	actions := card["actions"].([]interface{})
	require.Len(t, actions, 3)
	for _, a := range actions {
		action := a.(map[string]interface{})
		assert.Equal(t, "Action.Execute", action["type"])
		assert.NotEmpty(t, action["verb"])
		assert.Equal(t, "req-42", action["data"].(map[string]interface{})["request_id"])
	}
}

func TestBroker_Publish_AskUserWithoutRequestIDGetsOne(t *testing.T) {
	broker, card := publishAskUserCard(t, nil)

	actions := card["actions"].([]interface{})
	requestID, _ := actions[0].(map[string]interface{})["data"].(map[string]interface{})["request_id"].(string)
	require.NotEmpty(t, requestID)

	pending, err := broker.store.GetPendingAskUser(context.Background(), requestID)
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.Equal(t, []string{"approve", "reject"}, pending.Choices)
}

func TestBroker_AskUserCardButtonDeliversAnswer(t *testing.T) {
	broker, card := publishAskUserCard(t, map[string]string{"request_id": "req-42"})

	var payload inboundPayload
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/broker/inbound", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(hubServer.Close)
	broker.hubClient = NewHubClient(hubServer.URL, "", "", slog.Default())
	require.NoError(t, broker.store.CreateUserMapping(context.Background(), &TeamsUserMapping{
		TeamsUserID: "aad-user-1",
		ScionUserID: "scion-1",
		ScionEmail:  "user@example.com",
		LinkedAt:    time.Now(),
	}))

	// Build the invoke Teams sends for the first button, from the card JSON.
	approve := card["actions"].([]interface{})[0].(map[string]interface{})
	value, err := json.Marshal(map[string]interface{}{
		"action": map[string]interface{}{
			"type": approve["type"],
			"verb": approve["verb"],
			"data": approve["data"],
		},
		"trigger": "manual",
	})
	require.NoError(t, err)
	invoke := &Activity{
		Type:         "invoke",
		Name:         "adaptiveCard/action",
		ID:           "invoke-1",
		From:         ChannelAccount{ID: "user-1", Name: "Test User", AadObjectID: "aad-user-1"},
		Conversation: ConversationAccount{ID: "conv-1"},
		ServiceURL:   "https://smba.trafficmanager.net/test/",
		Value:        value,
	}

	resp, err := broker.HandleActivity(context.Background(), invoke)
	require.NoError(t, err)
	require.NotNil(t, resp)
	body, ok := resp.Body.(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "application/vnd.microsoft.card.adaptive", body["type"])

	require.NotNil(t, payload.Message, "expected the answer to be delivered to the hub")
	assert.Equal(t, "scion.project.proj-1.agent.dev-1.messages", payload.Topic)
	assert.Equal(t, "approve", payload.Message.Msg)
	assert.Equal(t, "user:user@example.com", payload.Message.Sender)
	assert.Equal(t, "req-42", payload.Message.Metadata["ask_request_id"])

	pending, err := broker.store.GetPendingAskUser(context.Background(), "req-42")
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.True(t, pending.Responded)
}

func TestBroker_Publish_AskUserRepublishKeepsAnsweredRequest(t *testing.T) {
	broker, sent := newAskUserBroker(t, nil)
	ctx := context.Background()
	publishAskUser(t, broker, sent, askUserMessage(map[string]string{"request_id": "req-42"}), 1)
	claimed, err := broker.store.MarkAskUserResponded(ctx, "req-42")
	require.NoError(t, err)
	require.True(t, claimed)
	before, err := broker.store.GetPendingAskUser(ctx, "req-42")
	require.NoError(t, err)

	publishAskUser(t, broker, sent, askUserMessage(map[string]string{"request_id": "req-42"}), 2)

	after, err := broker.store.GetPendingAskUser(ctx, "req-42")
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.True(t, after.Responded, "re-publishing must not reopen an answered request")
	assert.True(t, before.ExpiresAt.Equal(after.ExpiresAt), "re-publishing must not extend the expiry")
}

// pendingAskCreateErrorStore fails every pending ask-user write.
type pendingAskCreateErrorStore struct {
	Store
}

func (pendingAskCreateErrorStore) CreatePendingAskUser(context.Context, *PendingAskUser) error {
	return errors.New("database unavailable")
}

func TestBroker_Publish_AskUserStoreFailureSendsWithoutButtons(t *testing.T) {
	broker, sent := newAskUserBroker(t, func(s Store) Store { return pendingAskCreateErrorStore{Store: s} })

	activities := publishAskUser(t, broker, sent, askUserMessage(map[string]string{
		"request_id": "req-42",
		"choices":    `["Yes","No"]`,
	}), 1)

	require.Len(t, activities, 1)
	a := activities[0]
	assert.Empty(t, a.Attachments, "no buttons when the request could not be stored")
	assert.Contains(t, a.Text, "[dev-1] Deploy to production?")
	assert.Contains(t, a.Text, "Choices: Yes, No")
	assert.Contains(t, a.Text, "_Buttons are unavailable for this question. To answer, @-mention dev-1 in a linked channel._")
}

func TestBroker_Publish_PlainAskUserIsNotStored(t *testing.T) {
	broker, sent := newAskUserBroker(t, nil)
	msg := askUserMessage(map[string]string{"request_id": "req-plain"})
	msg.Plain = true

	activities := publishAskUser(t, broker, sent, msg, 1)

	assert.Empty(t, activities[0].Attachments)
	pending, err := broker.store.GetPendingAskUser(context.Background(), "req-plain")
	require.NoError(t, err)
	assert.Nil(t, pending, "plain-text questions have no buttons to answer")
}

func TestAskUserNoButtonsNote(t *testing.T) {
	assert.Equal(t, "_Buttons are unavailable for this question. To answer, @-mention dev-1 in a linked channel._", askUserNoButtonsNote("dev-1"))
	assert.Equal(t, "_Buttons are unavailable for this question. To answer, reply in a linked channel._", askUserNoButtonsNote(""))
}

func TestBroker_StorePendingAskUser_RequiresProjectAndAgent(t *testing.T) {
	broker, _ := testBrokerWithStore(t, nil)
	ctx := context.Background()
	for _, tt := range []struct{ name, project, sender string }{
		{"no project", "", "agent:dev-1"},
		{"no agent", "proj-1", "user:someone@example.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg := askUserMessage(map[string]string{"request_id": "req-" + tt.name})
			msg.Sender = tt.sender
			err := broker.storePendingAskUser(ctx, broker.store, msg, tt.project, "", "conv-1")
			require.Error(t, err)
			pending, err := broker.store.GetPendingAskUser(ctx, "req-"+tt.name)
			require.NoError(t, err)
			assert.Nil(t, pending)
		})
	}
}

func TestBroker_Publish_AskUserWithoutAgentSendsWithoutButtons(t *testing.T) {
	broker, sent := newAskUserBroker(t, nil)
	msg := askUserMessage(map[string]string{"request_id": "req-noagent"})
	msg.Sender = ""

	require.NoError(t, broker.Publish(context.Background(), projectkeys.BroadcastTopic("proj-1"), msg))
	require.Eventually(t, func() bool { return len(sent()) >= 1 }, 5*time.Second, 10*time.Millisecond)

	a := sent()[0]
	assert.Empty(t, a.Attachments)
	assert.Contains(t, a.Text, "To answer, reply in a linked channel.")
	pending, err := broker.store.GetPendingAskUser(context.Background(), "req-noagent")
	require.NoError(t, err)
	assert.Nil(t, pending)
}

func TestBroker_Publish_AskUserDeletesExpiredRequestsAtMostHourly(t *testing.T) {
	broker, sent := newAskUserBroker(t, nil)
	ctx := context.Background()
	expired := func(id string) {
		require.NoError(t, broker.store.CreatePendingAskUser(ctx, &PendingAskUser{
			RequestID: id, ProjectID: "proj-1", AgentSlug: "dev-1", ExpiresAt: time.Now().Add(-time.Hour),
		}))
	}

	expired("old-1")
	publishAskUser(t, broker, sent, askUserMessage(map[string]string{"request_id": "req-a"}), 1)
	got, err := broker.store.GetPendingAskUser(ctx, "old-1")
	require.NoError(t, err)
	assert.Nil(t, got, "expired request is deleted when a question is posted")

	// Within the interval, expired requests are not deleted again.
	expired("old-2")
	publishAskUser(t, broker, sent, askUserMessage(map[string]string{"request_id": "req-b"}), 2)
	got, err = broker.store.GetPendingAskUser(ctx, "old-2")
	require.NoError(t, err)
	assert.NotNil(t, got)

	// Once the interval has passed, they are deleted again.
	broker.mu.Lock()
	broker.lastAskCleanup = time.Now().Add(-askUserCleanupInterval)
	broker.mu.Unlock()
	publishAskUser(t, broker, sent, askUserMessage(map[string]string{"request_id": "req-c"}), 3)
	got, err = broker.store.GetPendingAskUser(ctx, "old-2")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestLinkedUserByTeamsID_NilStoreIsLinkCheckFailure(t *testing.T) {
	mapping, err := linkedUserByTeamsID(context.Background(), nil, "aad-user-1")
	assert.Nil(t, mapping)
	require.Error(t, err)
	assert.Equal(t, linkCheckFailedText, linkProblem(mapping, err, registerHint))

	broker, ms := testBrokerWithStore(t, nil)
	broker.store = nil
	handled, cmdErr := broker.commandHandler.Handle(context.Background(), testActivity("setup"))
	assert.True(t, handled)
	assert.NoError(t, cmdErr)
	require.Len(t, ms.sent, 1)
	assert.Equal(t, linkCheckFailedText, ms.sent[0].Text)
}

// TestBroker_Publish_ConversationContextForLinkedUser sends an inbound
// message from a linked Teams user, then publishes an agent reply addressed
// to that user's hub identity. The reply must go back to the saved
// conversation as a reply to the inbound activity (priority 3).
func TestBroker_Publish_ConversationContextForLinkedUser(t *testing.T) {
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer hubServer.Close()

	var mu sync.Mutex
	var sent []Activity
	var sentPaths []string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a Activity
		_ = json.NewDecoder(r.Body).Decode(&a)
		mu.Lock()
		sent = append(sent, a)
		sentPaths = append(sentPaths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ActivityResponse{ID: "out-act"})
	}))
	defer apiServer.Close()

	broker := NewBroker(slog.Default())
	configureBrokerWithAPI(t, broker, apiServer.URL)
	broker.mu.Lock()
	broker.hubClient = NewHubClient(hubServer.URL, "dGVzdC1rZXk=", "teams-broker-1", slog.Default())
	broker.mu.Unlock()

	ctx := context.Background()
	require.NoError(t, broker.store.CreateChannelLink(ctx, &ChannelLink{
		ConversationID: "conv-linked",
		ProjectID:      "proj-1",
		ProjectSlug:    "my-project",
		DefaultAgent:   "builder",
		LinkedAt:       time.Now(),
		Active:         true,
	}))
	require.NoError(t, broker.store.CreateUserMapping(ctx, &TeamsUserMapping{
		TeamsUserID: "aad-alice",
		ScionUserID: "hub-user-alice",
		ScionEmail:  "alice@example.com",
		LinkedAt:    time.Now(),
	}))

	_, err := broker.HandleActivity(ctx, &Activity{
		Type:         "message",
		ID:           "inbound-act",
		Text:         "builder please build",
		From:         ChannelAccount{ID: "29:alice", Name: "Alice", AadObjectID: "aad-alice"},
		Conversation: ConversationAccount{ID: "conv-linked"},
		ServiceURL:   apiServer.URL,
	})
	require.NoError(t, err)

	mu.Lock()
	sent, sentPaths = nil, nil
	mu.Unlock()

	err = broker.Publish(ctx, "scion.project.proj-1.agent.builder.messages", &messages.StructuredMessage{
		Version:     messages.Version,
		Sender:      "agent:builder",
		Recipient:   "user:alice@example.com",
		RecipientID: "hub-user-alice",
		Msg:         "build done",
		Type:        messages.TypeInstruction,
	})
	require.NoError(t, err)

	broker.mu.Lock()
	sq := broker.sendQueue
	broker.mu.Unlock()
	sq.Close()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, sent, 1, "paths: %v", sentPaths)
	assert.Contains(t, sentPaths[0], "conv-linked")
	assert.Equal(t, "inbound-act", sent[0].ReplyToID)
}
