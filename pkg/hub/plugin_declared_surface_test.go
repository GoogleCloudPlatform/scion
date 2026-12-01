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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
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

// ptone/scion#10233 + P5d R1: HTTP-level broker inbound surface binding for
// custom-named plugins on BOTH /api/v1/broker/inbound and
// /api/v1/broker/inbound/routed:
//
//	(a) an undeclared custom plugin ("acme-chat") is refused fail-closed with
//	    400 inbound_surface_mismatch for every external surface, storing no row;
//	(b) a declared custom plugin ("slack-eu" -> "slack") accepts surface "slack"
//	    and rejects surface "discord" with 400 inbound_surface_mismatch;
//	(c) the stored messages.channel is the spoke routing key ("slack-eu"), and
//	    the conversation is created on surface "slack" (not "native").
func TestPluginDeclaredSurface_CustomNamedInstanceBindsToDeclaredSurface(t *testing.T) {
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()
	agent.OwnerID = user.ID
	require.NoError(t, s.UpdateAgent(ctx, agent))
	grantProjectRole(t, s, user.ID, project.ID, "project-owner")
	srv.SetDispatcher(&brokerMockDispatcher{})
	setupDeclaredSurfaceChannels(t, srv, s, project,
		eventbus.NamedEventBus{Name: "web", Bus: nullSpokeEventBus{}},
		eventbus.NamedEventBus{Name: "slack-eu", Surface: "slack", Bus: nullSpokeEventBus{}},
	)

	// Register plugin-labelled brokers for both slack-eu (declared) and acme-chat (undeclared).
	slackEUBroker := &store.RuntimeBroker{
		ID:      tid("plugin-broker-slack-eu"),
		Name:    "plugin-slack-eu",
		Slug:    "plugin-slack-eu",
		Status:  store.BrokerStatusOnline,
		Labels:  map[string]string{pluginBrokerLabel: "slack-eu"},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, slackEUBroker))

	acmeBroker := &store.RuntimeBroker{
		ID:      tid("plugin-broker-acme-chat"),
		Name:    "plugin-acme-chat",
		Slug:    "plugin-acme-chat",
		Status:  store.BrokerStatusOnline,
		Labels:  map[string]string{pluginBrokerLabel: "acme-chat"},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, acmeBroker))

	postInbound := func(t *testing.T, brokerID, surface, extRef, text string) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(inboundMessageRequest{
			Topic:       "scion.project." + project.ID + ".agent." + agent.Slug + ".messages",
			Surface:     surface,
			ExternalRef: extRef,
			Message: &messages.StructuredMessage{
				Version:   messages.Version,
				Sender:    "user:" + user.Email,
				Recipient: "agent:" + agent.Slug,
				Msg:       text,
				Type:      messages.TypeInstruction,
			},
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/broker/inbound", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(brokerID)))
		rec := httptest.NewRecorder()
		srv.handleBrokerInbound(rec, req)
		return rec
	}

	postRouted := func(t *testing.T, brokerID, surface, extRef, text string) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(routedInboundRequest{
			ProjectID:    project.ID,
			DefaultAgent: agent.Slug,
			Surface:      surface,
			ExternalRef:  extRef,
			Message: &messages.StructuredMessage{
				Version: messages.Version,
				Sender:  "user:" + user.Email,
				Msg:     text,
				Type:    messages.TypeInstruction,
			},
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/broker/inbound/routed", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(brokerID)))
		rec := httptest.NewRecorder()
		srv.handleBrokerInboundRouted(rec, req)
		return rec
	}

	// (a) Undeclared custom plugin ("acme-chat") fails closed with 400
	//     inbound_surface_mismatch for every external surface on BOTH endpoints,
	//     and stores zero message rows.
	for _, surf := range []string{"slack", "discord", "telegram", "teams", "gchat"} {
		recIn := postInbound(t, acmeBroker.ID, surf, "ext-"+surf, "undeclared inbound "+surf)
		require.Equal(t, http.StatusBadRequest, recIn.Code, "inbound acme-chat %s: %s", surf, recIn.Body.String())
		assert.Contains(t, recIn.Body.String(), ErrCodeInboundSurfaceMismatch)

		recRouted := postRouted(t, acmeBroker.ID, surf, "ext-"+surf, "undeclared routed "+surf)
		require.Equal(t, http.StatusBadRequest, recRouted.Code, "routed acme-chat %s: %s", surf, recRouted.Body.String())
		assert.Contains(t, recRouted.Body.String(), ErrCodeInboundSurfaceMismatch)
	}
	rowsAfterA, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: project.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, rowsAfterA.Items, "undeclared plugin refusals must not persist any message row")

	// (b) Declared custom plugin ("slack-eu" -> "slack") rejects mismatched surface
	//     "discord" on BOTH endpoints with 400 inbound_surface_mismatch and zero rows.
	recMisIn := postInbound(t, slackEUBroker.ID, "discord", "1234567890", "mismatched inbound")
	require.Equal(t, http.StatusBadRequest, recMisIn.Code, "inbound mismatch: %s", recMisIn.Body.String())
	assert.Contains(t, recMisIn.Body.String(), ErrCodeInboundSurfaceMismatch)

	recMisRouted := postRouted(t, slackEUBroker.ID, "discord", "1234567890", "mismatched routed")
	require.Equal(t, http.StatusBadRequest, recMisRouted.Code, "routed mismatch: %s", recMisRouted.Body.String())
	assert.Contains(t, recMisRouted.Body.String(), ErrCodeInboundSurfaceMismatch)

	rowsAfterMis, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: project.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, rowsAfterMis.Items, "mismatched surface refusals must not persist any message row")

	// (b)+(c) Declared custom plugin ("slack-eu" -> "slack") accepts surface "slack"
	//         on BOTH /broker/inbound and /broker/inbound/routed, creates the
	//         conversation on surface "slack" (not "native"), and stores
	//         messages.channel == "slack-eu" (the spoke routing key).
	const threadID = "C999:1700000000.000200"
	recOKIn := postInbound(t, slackEUBroker.ID, "slack", threadID, "inbound via slack-eu")
	require.Equal(t, http.StatusOK, recOKIn.Code, "inbound slack-eu: %s", recOKIn.Body.String())

	extRef, err := messaging.ThreadConversationExternalRef(project.ID, threadID)
	require.NoError(t, err)
	_, err = s.GetConversationByExternalRef(ctx, "native", extRef)
	assert.ErrorIs(t, err, store.ErrNotFound, "no native conversation should be created for slack-eu")

	slackConv, err := s.GetConversationByExternalRef(ctx, "slack", extRef)
	require.NoError(t, err)
	assert.Equal(t, "slack", slackConv.Surface)

	const routedThreadID = "C999:1700000000.000300"
	recOKRouted := postRouted(t, slackEUBroker.ID, "slack", routedThreadID, "routed via slack-eu")
	require.Equal(t, http.StatusOK, recOKRouted.Code, "routed slack-eu: %s", recOKRouted.Body.String())

	routedExtRef, err := messaging.ThreadConversationExternalRef(project.ID, routedThreadID)
	require.NoError(t, err)
	routedConv, err := s.GetConversationByExternalRef(ctx, "slack", routedExtRef)
	require.NoError(t, err)
	assert.Equal(t, "slack", routedConv.Surface)

	// Verify stored messages.channel == "slack-eu" for both endpoints.
	for _, tc := range []struct {
		name   string
		convID string
	}{
		{"inbound", slackConv.ID},
		{"routed", routedConv.ID},
	} {
		msgs, listErr := s.ListMessages(ctx, store.MessageFilter{ConversationID: tc.convID}, store.ListOptions{Limit: 10})
		require.NoError(t, listErr)
		require.NotEmpty(t, msgs.Items, "%s must persist a message row", tc.name)
		assert.Equal(t, "slack-eu", msgs.Items[0].Channel, "%s stored messages.channel must be spoke routing key", tc.name)
	}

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
