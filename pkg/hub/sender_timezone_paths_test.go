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
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
)

// A human with a profile time zone who writes in native chat, in a DM with
// an agent or in a topic routed to its default agent, has the zone in the
// dispatched message; a client-supplied value never reaches the agent.
func TestSenderTimezone_NativeChatSend(t *testing.T) {
	f := newSendFixture(t)
	enableWriteDenySwitch(t, f.srv) // render the hub envelope, so it is checked too
	setUserTimezone(t, f.st, f.ua, "Asia/Tokyo")
	require.NoError(t, f.wcs.UpdateTopic(context.Background(), f.topicA, TopicUpdate{DefaultAgent: &f.target.Slug}))
	agentDM := dmKeyFor(t, "user", f.ua.ID, "agent", f.target.ID)

	for route, key := range map[string]string{"agent DM": agentDM, "topic": f.topicA} {
		content := "hello via " + route
		before := len(f.disp.getCalls())
		got := f.send(t, f.ua, key, map[string]interface{}{
			"content":  content,
			"metadata": map[string]string{messages.MetadataSenderTimezone: "Pacific/Fake"},
		})
		require.Equal(t, http.StatusCreated, got.status, "%s: %s", route, got.body)
		require.Greater(t, len(f.disp.getCalls()), before, "%s: the send reached the agent", route)
		sm := f.lastDispatch(t, f.target).StructuredMessage
		require.NotNil(t, sm, route)
		require.Equal(t, content, sm.Msg, "%s: this route's own dispatch", route)
		assert.Equal(t, "Asia/Tokyo", sm.Metadata[messages.MetadataSenderTimezone], route)
		require.NotEmpty(t, sm.DeliveryText, "%s: the envelope switch is on", route)
		assert.Contains(t, sm.DeliveryText, `"sender_timezone": "Asia/Tokyo"`, route)
		assert.NotContains(t, sm.DeliveryText, "Pacific/Fake", route)
		assert.NotContains(t, messages.FormatForDelivery(sm), "Pacific/Fake", route)
	}
}

// An agent's send never carries a sender time zone: a value the agent
// supplies is dropped on both agent send routes, and the agent's owner's
// profile zone is not applied either.
func TestSenderTimezone_AgentSenderSpoofStripped(t *testing.T) {
	f := newSendFixture(t)
	setUserTimezone(t, f.st, f.ua, "Asia/Tokyo") // the agents' owner
	spoof := map[string]string{messages.MetadataSenderTimezone: "Pacific/Fake"}

	body := f.messageBody(f.target, "structured hello", nil)
	body.StructuredMessage.Metadata = spoof
	rec := f.agentRequest(t, f.sender, jsonRequest(t, "/api/v1/agents/"+f.target.ID+"/message", body))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sm := f.lastDispatch(t, f.target).StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, "structured hello", sm.Msg)
	assert.NotContains(t, sm.Metadata, messages.MetadataSenderTimezone)
	assert.NotContains(t, sm.DeliveryText, "sender_timezone")

	// The outbound route reaches another agent through a conversation
	// reference (as the agent-to-agent parity tests do).
	dm, err := messaging.ResolveOrCreateDMConversation(context.Background(), f.st, f.st, slog.Default(),
		"agent", f.sender.ID, "agent", f.target.ID)
	require.NoError(t, err)
	rec = f.outbound(t, f.sender, OutboundMessageRequest{
		ConversationRef: "conv:" + dm.ConversationID, Msg: "outbound hello", Type: messages.TypeInstruction, Metadata: spoof,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sm = f.lastDispatch(t, f.target).StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, "outbound hello", sm.Msg)
	assert.NotContains(t, sm.Metadata, messages.MetadataSenderTimezone)
	assert.NotContains(t, sm.DeliveryText, "sender_timezone")
}

// Native chat sends support client_timezone when the sender is on Auto,
// give precedence to a pinned profile zone, and ignore invalid client values.
func TestSenderTimezone_NativeChatClientTimezone(t *testing.T) {
	f := newSendFixture(t)
	enableWriteDenySwitch(t, f.srv)
	agentDM := dmKeyFor(t, "user", f.ua.ID, "agent", f.target.ID)

	// Auto (no pinned zone) + valid client_timezone -> stamped with source="auto".
	got := f.send(t, f.ua, agentDM, map[string]interface{}{
		"content":         "auto zone message",
		"client_timezone": "America/Chicago",
		"metadata":        map[string]string{messages.MetadataSenderTimezone: "Pacific/Fake"},
	})
	require.Equal(t, http.StatusCreated, got.status, got.body)
	sm := f.lastDispatch(t, f.target).StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, "America/Chicago", sm.Metadata[messages.MetadataSenderTimezone])
	assert.Equal(t, messages.SenderTimezoneSourceAuto, sm.Metadata[messages.MetadataSenderTimezoneSource])
	assert.Contains(t, sm.DeliveryText, `"sender_timezone": "America/Chicago"`)
	assert.Contains(t, sm.DeliveryText, `"sender_timezone_source": "auto"`)

	// Auto + invalid client_timezone -> neither key set.
	got = f.send(t, f.ua, agentDM, map[string]interface{}{
		"content":         "bad zone message",
		"client_timezone": "Local",
	})
	require.Equal(t, http.StatusCreated, got.status, got.body)
	sm = f.lastDispatch(t, f.target).StructuredMessage
	require.NotNil(t, sm)
	assert.NotContains(t, sm.Metadata, messages.MetadataSenderTimezone)
	assert.NotContains(t, sm.Metadata, messages.MetadataSenderTimezoneSource)

	// Pinned profile zone wins over client_timezone and omits source.
	setUserTimezone(t, f.st, f.ua, "Asia/Tokyo")
	got = f.send(t, f.ua, agentDM, map[string]interface{}{
		"content":         "pinned beats auto",
		"client_timezone": "America/Chicago",
	})
	require.Equal(t, http.StatusCreated, got.status, got.body)
	sm = f.lastDispatch(t, f.target).StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, "Asia/Tokyo", sm.Metadata[messages.MetadataSenderTimezone])
	assert.NotContains(t, sm.Metadata, messages.MetadataSenderTimezoneSource)
}

// Broadcasts relayed through MessageBrokerProxy preserve hub-stamped
// sender_timezone (pinned and auto-detected) across deliverToAgent's
// StripReservedMetadata pass (ptone/scion#6917, ptone/scion#10366).
func TestSenderTimezone_BrokerBroadcastPreservesZone(t *testing.T) {
	f := newVisitorMessagingFixture(t)
	ctx := context.Background()
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	f.srv.SetEventPublisher(events)
	bus := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = bus.Close() })
	proxy := NewMessageBrokerProxy(bus, f.st, events, func() AgentDispatcher { return f.dispatcher }, slog.Default())
	require.NoError(t, proxy.EnsureProjectSubscriptions(ctx, f.agent.ProjectID))
	f.srv.SetMessageBrokerProxy(proxy)

	// 1. Auto (no pinned zone) + valid client_timezone -> stamped with source="auto".
	body := map[string]interface{}{
		"structured_message": map[string]interface{}{
			"version":  messages.Version,
			"msg":      "auto broadcast",
			"type":     "instruction",
			"metadata": map[string]string{messages.MetadataSenderTimezone: "Pacific/Fake"},
		},
		"client_timezone": "America/Denver",
	}
	rec := doRequestAsUser(t, f.srv, f.owner, http.MethodPost, "/api/v1/projects/"+f.agent.ProjectID+"/broadcast", body)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	require.Eventually(t, func() bool { return len(f.dispatcher.getCalls()) >= 1 }, 5*time.Second, 10*time.Millisecond)
	calls := f.dispatcher.getCalls()
	require.Len(t, calls, 1)
	sm := calls[0].StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, "America/Denver", sm.Metadata[messages.MetadataSenderTimezone])
	assert.Equal(t, messages.SenderTimezoneSourceAuto, sm.Metadata[messages.MetadataSenderTimezoneSource])

	// 2. Pinned profile zone wins over client_timezone and omits source.
	setUserTimezone(t, f.st, f.owner, "Europe/Berlin")
	rec = doRequestAsUser(t, f.srv, f.owner, http.MethodPost, "/api/v1/projects/"+f.agent.ProjectID+"/broadcast", body)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	require.Eventually(t, func() bool { return len(f.dispatcher.getCalls()) >= 2 }, 5*time.Second, 10*time.Millisecond)
	calls = f.dispatcher.getCalls()
	require.Len(t, calls, 2)
	sm = calls[1].StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, "Europe/Berlin", sm.Metadata[messages.MetadataSenderTimezone])
	assert.NotContains(t, sm.Metadata, messages.MetadataSenderTimezoneSource)
}
