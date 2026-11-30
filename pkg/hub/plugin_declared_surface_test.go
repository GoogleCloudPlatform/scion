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
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupDeclaredSurfaceChannels(t *testing.T, srv *Server, s store.Store, project *store.Project, spokes ...eventbus.NamedEventBus) {
	t.Helper()
	buses := []eventbus.NamedEventBus{
		{Name: eventbus.InProcessBusName, Bus: eventbus.NewInProcessEventBus(slog.Default())},
	}
	buses = append(buses, spokes...)
	fanout := eventbus.NewFanOutEventBus(buses, slog.Default())
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	proxy := NewMessageBrokerProxy(fanout, s, events,
		func() AgentDispatcher { return nil }, slog.Default())
	proxy.Start()
	t.Cleanup(func() {
		proxy.Stop()
		_ = fanout.Close()
	})
	srv.SetMessageBrokerProxy(proxy)
	proxy.subscribeProjectUserMessages(project.ID)
}

// ptone/scion#10233: a custom-named broker plugin instance ("slack-eu") with a
// declared surface ("slack") creates and resolves inbound, outbound, and read
// conversations on the "slack" surface instead of falling back to "native".
func TestPluginDeclaredSurface_CustomNamedInstanceBindsToDeclaredSurface(t *testing.T) {
	srv, s, project, agent, user := def138Setup(t)
	setupDeclaredSurfaceChannels(t, srv, s, project,
		eventbus.NamedEventBus{Name: "web", Bus: nullSpokeEventBus{}},
		eventbus.NamedEventBus{Name: "slack-eu", Surface: "slack", Bus: nullSpokeEventBus{}},
	)

	// Inbound Phase 5 resolution on custom-named channel "slack-eu" creates
	// the conversation on the declared "slack" surface (not "native").
	const threadID = "C999:1700000000.000200"
	inbound, err := srv.resolvePhase5Conversation(context.Background(), threadID, project.ID, user.ID, agent.ID, "slack-eu")
	require.NoError(t, err)
	require.NotNil(t, inbound)
	assert.Equal(t, "slack", inbound.Surface)

	// No native conversation was created.
	extRef, err := messaging.ThreadConversationExternalRef(project.ID, threadID)
	require.NoError(t, err)
	_, err = s.GetConversationByExternalRef(context.Background(), "native", extRef)
	assert.ErrorIs(t, err, store.ErrNotFound, "no native conversation should be created for slack-eu")

	// The conversation was created on the declared "slack" surface.
	slackConv, err := s.GetConversationByExternalRef(context.Background(), "slack", extRef)
	require.NoError(t, err)
	assert.Equal(t, inbound.ConversationID, slackConv.ID)
	assert.Equal(t, "slack", slackConv.Surface)

	// Outbound reply addressed via conversation_ref reuses the exact same "slack" conversation.
	rr := postOutboundRequest(t, srv, project.ID, agent.ID, OutboundMessageRequest{
		Msg:             "outbound to custom-named slack-eu thread",
		ConversationRef: "conv:" + slackConv.ID,
	})
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	outboundConvID, _ := body["conversation_id"].(string)
	assert.Equal(t, slackConv.ID, outboundConvID)

	// Read-switch endpoint resolves the thread on the declared "slack" surface.
	readRec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agent.ID+"/messages?channel=slack-eu&thread_id="+threadID, nil)
	require.Equal(t, http.StatusOK, readRec.Code, "read-switch body: %s", readRec.Body.String())

	// Outbound gate and surface helpers reflect the declared surface.
	assert.False(t, srv.outboundThreadGateApplies("slack-eu"))
	assert.Equal(t, "slack", srv.outboundThreadSurface("group", "slack-eu"))
}

// ptone/scion#10233: plugins without a declared surface preserve existing
// name-based mapping, and a custom-named plugin declaring "native" behaves
// like a native channel.
func TestPluginDeclaredSurface_DefaultAndNativeBehavior(t *testing.T) {
	srv, s, project, _, _ := def138Setup(t)
	setupDeclaredSurfaceChannels(t, srv, s, project,
		eventbus.NamedEventBus{Name: "slack", Bus: nullSpokeEventBus{}},
		eventbus.NamedEventBus{Name: "custom-unmapped", Bus: nullSpokeEventBus{}},
		eventbus.NamedEventBus{Name: "custom-native", Surface: "native", Bus: nullSpokeEventBus{}},
		eventbus.NamedEventBus{Name: "chat-eu", ChannelID: "gchat-eu", Surface: "gchat", Bus: nullSpokeEventBus{}},
	)

	bp := srv.GetMessageBrokerProxy()
	require.NotNil(t, bp)

	// Default: name-based mapping still works when Surface is omitted.
	assert.Equal(t, "slack", bp.ChannelToSurface("slack", slog.Default()))
	surf, err := bp.ChannelToSurfaceStrict("slack")
	require.NoError(t, err)
	assert.Equal(t, "slack", surf)

	// Default: unmapped custom name without Surface falls back to native (lenient)
	// and errors (strict), matching prior behavior.
	assert.Equal(t, "native", bp.ChannelToSurface("custom-unmapped", slog.Default()))
	_, err = bp.ChannelToSurfaceStrict("custom-unmapped")
	require.Error(t, err)

	// Custom plugin declaring "native" is gated like native.
	assert.True(t, srv.outboundThreadGateApplies("custom-native"))
	assert.Equal(t, "", srv.outboundThreadSurface("group", "custom-native"))

	// Custom plugin with both ChannelID and Surface resolves by ChannelID and Name.
	assert.Equal(t, "gchat", bp.ChannelToSurface("gchat-eu", slog.Default()))
	assert.Equal(t, "gchat", bp.ChannelToSurface("chat-eu", slog.Default()))
	surf, err = bp.ChannelToSurfaceStrict("gchat-eu")
	require.NoError(t, err)
	assert.Equal(t, "gchat", surf)
}

// ptone/scion#10233: invalid declared surfaces are rejected at spoke
// registration and never silently accepted by ChannelToSurfaceStrict.
func TestPluginDeclaredSurface_InvalidSurfaceRejected(t *testing.T) {
	srv, s, project, _, _ := def138Setup(t)
	setupDeclaredSurfaceChannels(t, srv, s, project,
		eventbus.NamedEventBus{Name: "bypassed-invalid", Surface: "carrier-pigeon", Bus: nullSpokeEventBus{}},
	)

	bp := srv.GetMessageBrokerProxy()
	require.NotNil(t, bp)

	// AddSpoke rejects an invalid declared surface with a clear error.
	fanout, ok := bp.bus.(*eventbus.FanOutEventBus)
	require.True(t, ok)
	err := fanout.AddSpoke(eventbus.NamedEventBus{
		Name:    "bad-spoke",
		Surface: "carrier-pigeon",
		Bus:     nullSpokeEventBus{},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid surface")

	// Even if a spoke bypassed AddSpoke validation, ChannelToSurfaceStrict
	// must refuse it rather than returning the invalid surface.
	_, err = bp.ChannelToSurfaceStrict("bypassed-invalid")
	require.Error(t, err)
}

// ptone/scion#10233 (review-1 Optional 1): when spoke A owns channel "b" as its
// RoutingKey with no declared surface, and spoke B happens to have Name "b"
// with a different ChannelID and a declared surface, spoke A is authoritative
// and declaredSurface("b") must return "" rather than falling through to spoke B.
func TestPluginDeclaredSurface_RoutingKeyOwnerIsAuthoritative(t *testing.T) {
	srv, s, project, _, _ := def138Setup(t)
	setupDeclaredSurfaceChannels(t, srv, s, project,
		eventbus.NamedEventBus{Name: "a", ChannelID: "b", Surface: "", Bus: nullSpokeEventBus{}},
		eventbus.NamedEventBus{Name: "b", ChannelID: "c", Surface: "slack", Bus: nullSpokeEventBus{}},
	)

	bp := srv.GetMessageBrokerProxy()
	require.NotNil(t, bp)

	assert.Equal(t, "", bp.declaredSurface("b"), "spoke A owns routing key 'b' with no surface; must not fall through to spoke B's Name")
	_, err := bp.ChannelToSurfaceStrict("b")
	require.Error(t, err)
	assert.Equal(t, "native", bp.ChannelToSurface("b", slog.Default()))

	// Spoke B's own routing key ("c") still resolves to its declared surface.
	assert.Equal(t, "slack", bp.declaredSurface("c"))
	surf, err := bp.ChannelToSurfaceStrict("c")
	require.NoError(t, err)
	assert.Equal(t, "slack", surf)
}
