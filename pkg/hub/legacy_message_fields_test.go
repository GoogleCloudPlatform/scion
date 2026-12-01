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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindLegacyMessageField_ValueSensitive(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		policy    legacyFieldPolicy
		wantField string
		wantRepl  string
	}{
		{
			name:      "agent message: non-empty top-level channel rejected",
			body:      `{"channel":"slack","structured_message":{"msg":"hi"}}`,
			policy:    legacyPolicyAgentMessage,
			wantField: "channel",
			wantRepl:  legacyReplacementChannel,
		},
		{
			name:      "agent message: non-empty nested channel rejected",
			body:      `{"structured_message":{"msg":"hi","channel":"discord"}}`,
			policy:    legacyPolicyAgentMessage,
			wantField: "channel",
			wantRepl:  legacyReplacementChannel,
		},
		{
			name:      "agent message: non-empty thread_id rejected",
			body:      `{"structured_message":{"msg":"hi","thread_id":"t-1"}}`,
			policy:    legacyPolicyAgentMessage,
			wantField: "thread_id",
			wantRepl:  legacyReplacementThreadID,
		},
		{
			name:      "agent message: observer_only true rejected",
			body:      `{"structured_message":{"msg":"hi","observer_only":true}}`,
			policy:    legacyPolicyAgentMessage,
			wantField: "observer_only",
			wantRepl:  legacyReplacementObserverOnly,
		},
		{
			name:      "agent message: top-level plain true rejected",
			body:      `{"plain":true,"structured_message":{"msg":"hi"}}`,
			policy:    legacyPolicyAgentMessage,
			wantField: "plain",
			wantRepl:  legacyReplacementPlain,
		},
		{
			name:      "agent message: nested plain true rejected",
			body:      `{"structured_message":{"msg":"hi","plain":true}}`,
			policy:    legacyPolicyAgentMessage,
			wantField: "plain",
			wantRepl:  legacyReplacementPlain,
		},
		{
			name:      "agent message: zero values and recipients accepted",
			body:      `{"plain":false,"channel":"","thread_id":"","observer_only":false,"structured_message":{"msg":"hi","plain":false,"channel":"","thread_id":"","observer_only":false,"recipient":"","recipients":"agent:a,agent:b"}}`,
			policy:    legacyPolicyAgentMessage,
			wantField: "",
		},
		{
			name:      "outbound message: non-empty channel rejected",
			body:      `{"recipient":"user:alice","msg":"hi","channel":"slack"}`,
			policy:    legacyPolicyOutboundMessage,
			wantField: "channel",
			wantRepl:  legacyReplacementChannel,
		},
		{
			name:      "outbound message: non-empty thread_id rejected",
			body:      `{"recipient":"user:alice","msg":"hi","thread_id":"t-1"}`,
			policy:    legacyPolicyOutboundMessage,
			wantField: "thread_id",
			wantRepl:  legacyReplacementThreadID,
		},
		{
			name:      "outbound message: empty channel and thread_id accepted",
			body:      `{"recipient":"user:alice","msg":"hi","channel":"","thread_id":""}`,
			policy:    legacyPolicyOutboundMessage,
			wantField: "",
		},
		{
			name:      "broadcast: non-empty channel rejected",
			body:      `{"structured_message":{"msg":"hi","channel":"slack"}}`,
			policy:    legacyPolicyBroadcast,
			wantField: "channel",
			wantRepl:  legacyReplacementChannel,
		},
		{
			name:      "broadcast: plain true rejected",
			body:      `{"structured_message":{"msg":"hi","plain":true}}`,
			policy:    legacyPolicyBroadcast,
			wantField: "plain",
			wantRepl:  legacyReplacementPlain,
		},
		{
			name:      "scheduled payload: plain true allowed",
			body:      `{"agentName":"coder","message":"hi","plain":true}`,
			policy:    legacyPolicyScheduledPayload,
			wantField: "",
		},
		{
			name:      "scheduled payload: non-empty channel rejected",
			body:      `{"agentName":"coder","message":"hi","channel":"slack"}`,
			policy:    legacyPolicyScheduledPayload,
			wantField: "channel",
			wantRepl:  legacyReplacementChannel,
		},
		{
			name:      "scheduled payload: non-empty thread_id rejected",
			body:      `{"agentName":"coder","message":"hi","thread_id":"t-1"}`,
			policy:    legacyPolicyScheduledPayload,
			wantField: "thread_id",
			wantRepl:  legacyReplacementThreadID,
		},
		{
			name:      "scheduled payload: observer_only true rejected",
			body:      `{"agentName":"coder","message":"hi","observer_only":true}`,
			policy:    legacyPolicyScheduledPayload,
			wantField: "observer_only",
			wantRepl:  legacyReplacementObserverOnly,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			field, repl := findLegacyMessageField([]byte(tt.body), tt.policy)
			assert.Equal(t, tt.wantField, field)
			if tt.wantRepl != "" {
				assert.Equal(t, tt.wantRepl, repl)
			}
		})
	}
}

func TestLegacyMessageField_HTTP_AgentMessage_Outbound_Broadcast_Scheduled(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID:   "11111111-1111-4111-8111-111111111110",
		Name: "Legacy 400 Project",
		Slug: "legacy-400",
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	agent := &store.Agent{
		ID:        "11111111-1111-4111-8111-111111111111",
		Slug:      "coder",
		Name:      "coder",
		ProjectID: proj.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	assertLegacy400 := func(t *testing.T, rec *httptest.ResponseRecorder, wantField string) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		var errResp struct {
			Error struct {
				Code    string                 `json:"code"`
				Message string                 `json:"message"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, ErrCodeLegacyMessageField, errResp.Error.Code)
		assert.Equal(t, wantField, errResp.Error.Details["field"])
		assert.NotEmpty(t, errResp.Error.Details["replacement"])
	}

	// 1. POST /api/v1/agents/{id}/message and project-scoped twin reject legacy fields before side effects.
	for _, path := range []string{
		"/api/v1/agents/" + agent.ID + "/message",
		"/api/v1/projects/" + proj.ID + "/agents/" + agent.Slug + "/message",
	} {
		for _, tc := range []struct {
			name      string
			body      string
			wantField string
		}{
			{"channel", `{"structured_message":{"version":1,"sender":"user:a","recipient":"agent:coder","msg":"hi","type":"instruction","channel":"slack"}}`, "channel"},
			{"thread_id", `{"structured_message":{"version":1,"sender":"user:a","recipient":"agent:coder","msg":"hi","type":"instruction","thread_id":"t-1"}}`, "thread_id"},
			{"observer_only", `{"structured_message":{"version":1,"sender":"user:a","recipient":"agent:coder","msg":"hi","type":"instruction","observer_only":true}}`, "observer_only"},
			{"plain_top", `{"plain":true,"structured_message":{"version":1,"sender":"user:a","recipient":"agent:coder","msg":"hi","type":"instruction"}}`, "plain"},
			{"plain_nested", `{"structured_message":{"version":1,"sender":"user:a","recipient":"agent:coder","msg":"hi","type":"instruction","plain":true}}`, "plain"},
		} {
			t.Run(path+"_"+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(tc.body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+testDevToken)
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				assertLegacy400(t, rec, tc.wantField)
			})
		}
	}

	// Verify no messages were stored as a side effect.
	msgs, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, msgs.Items, "rejected legacy_message_field requests must not persist any messages")

	// 2. POST /api/v1/agents/{id}/outbound-message rejects non-empty channel and thread_id.
	agentIdent := agentIdentityFor(agent.ID, proj.ID, ScopeAgentNotify)
	for _, tc := range []struct {
		name      string
		body      string
		wantField string
	}{
		{"channel", `{"recipient":"user:alice","msg":"hi","channel":"slack"}`, "channel"},
		{"thread_id", `{"recipient":"user:alice","msg":"hi","thread_id":"t-1"}`, "thread_id"},
	} {
		t.Run("outbound_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/outbound-message", bytes.NewBufferString(tc.body))
			req = req.WithContext(contextWithIdentity(req.Context(), agentIdent))
			rec := httptest.NewRecorder()
			srv.handleAgentOutboundMessage(rec, req, agent.ID)
			assertLegacy400(t, rec, tc.wantField)
		})
	}

	// 3. POST /api/v1/projects/{p}/broadcast rejects channel, thread_id, observer_only, plain:true.
	for _, tc := range []struct {
		name      string
		body      string
		wantField string
	}{
		{"channel", `{"structured_message":{"version":1,"msg":"hi","type":"instruction","channel":"slack"}}`, "channel"},
		{"thread_id", `{"structured_message":{"version":1,"msg":"hi","type":"instruction","thread_id":"t-1"}}`, "thread_id"},
		{"observer_only", `{"structured_message":{"version":1,"msg":"hi","type":"instruction","observer_only":true}}`, "observer_only"},
		{"plain", `{"structured_message":{"version":1,"msg":"hi","type":"instruction","plain":true}}`, "plain"},
	} {
		t.Run("broadcast_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/broadcast", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			assertLegacy400(t, rec, tc.wantField)
		})
	}

	// 4. Scheduled payload validation rejects channel/thread_id/observer_only and allows plain:true.
	t.Run("scheduled_payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/scheduled-events", nil)
		for _, tc := range []struct {
			payload   string
			wantField string
		}{
			{`{"agentName":"coder","message":"hi","channel":"slack"}`, "channel"},
			{`{"agentName":"coder","message":"hi","thread_id":"t-1"}`, "thread_id"},
			{`{"agentName":"coder","message":"hi","observer_only":true}`, "observer_only"},
		} {
			rec := httptest.NewRecorder()
			ok := srv.validateAndRejectScheduledPayload(rec, req, "message", tc.payload)
			assert.False(t, ok)
			assertLegacy400(t, rec, tc.wantField)
		}

		// plain:true is explicitly allowed on scheduled payloads (D4).
		rec := httptest.NewRecorder()
		ok := srv.validateAndRejectScheduledPayload(rec, req, "message", `{"agentName":"coder","message":"hi","plain":true}`)
		assert.True(t, ok, "plain:true must be accepted on scheduled payloads; body=%s", rec.Body.String())
	})
}

func TestBrokerInbound_SurfaceRequired_Binding_NativeRefusal_LengthBounds(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Wire a FanOutEventBus with a slack spoke so plugin identity binding resolves ChannelID.
	inproc := eventbus.NewInProcessEventBus(slog.Default())
	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: eventbus.InProcessBusName, Bus: inproc},
		{Name: "slack", ChannelID: "slack", Bus: eventbus.NewInProcessEventBus(slog.Default())},
	}, slog.Default())
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(fanout, s, nil, nil, slog.Default()))

	slackBrokerID := "22222222-2222-4222-8222-222222222221"
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:      slackBrokerID,
		Name:    "slack-plugin",
		Slug:    "slack-plugin",
		Status:  store.BrokerStatusOnline,
		Labels:  map[string]string{pluginBrokerLabel: "slack"},
		Created: time.Now(),
		Updated: time.Now(),
	}))
	brokerIdent := NewBrokerIdentity(slackBrokerID)

	callInbound := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/broker/inbound", bytes.NewBufferString(body))
		req = req.WithContext(contextWithIdentity(req.Context(), brokerIdent))
		rec := httptest.NewRecorder()
		srv.handleBrokerInbound(rec, req)
		return rec
	}

	assertCode := func(t *testing.T, rec *httptest.ResponseRecorder, wantCode string) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		var errResp struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, wantCode, errResp.Error.Code)
	}

	t.Run("missing surface returns 400 inbound_surface_required", func(t *testing.T) {
		rec := callInbound(`{"topic":"scion.project.p1.agent.a1.messages","message":{"version":1,"sender":"user:a","msg":"hi","type":"instruction"}}`)
		assertCode(t, rec, ErrCodeInboundSurfaceRequired)
	})

	t.Run("surface native refused with 400", func(t *testing.T) {
		rec := callInbound(`{"topic":"scion.project.p1.agent.a1.messages","surface":"native","message":{"version":1,"sender":"user:a","msg":"hi","type":"instruction"}}`)
		assertCode(t, rec, ErrCodeValidationError)
	})

	t.Run("mismatched surface returns 400 inbound_surface_mismatch", func(t *testing.T) {
		rec := callInbound(`{"topic":"scion.project.p1.agent.a1.messages","surface":"discord","message":{"version":1,"sender":"user:a","msg":"hi","type":"instruction"}}`)
		assertCode(t, rec, ErrCodeInboundSurfaceMismatch)
	})

	t.Run("mismatched message.channel returns 400 inbound_surface_mismatch", func(t *testing.T) {
		rec := callInbound(`{"topic":"scion.project.p1.agent.a1.messages","surface":"slack","message":{"version":1,"sender":"user:a","msg":"hi","type":"instruction","channel":"discord"}}`)
		assertCode(t, rec, ErrCodeInboundSurfaceMismatch)
	})

	t.Run("length bounds > 1024 refused with 400", func(t *testing.T) {
		longVal := strings.Repeat("x", maxInboundConversationFieldLen+1)
		for _, field := range []string{"display_name", "external_ref", "parent_ref", "legacy_ref"} {
			payload := map[string]interface{}{
				"topic":   "scion.project.p1.agent.a1.messages",
				"surface": "slack",
				field:     longVal,
				"message": map[string]interface{}{
					"version": 1, "sender": "user:a", "msg": "hi", "type": "instruction",
				},
			}
			if field == "parent_ref" {
				payload["external_ref"] = "C1:1.0"
			}
			raw, _ := json.Marshal(payload)
			rec := callInbound(string(raw))
			assertCode(t, rec, ErrCodeValidationError)
		}
	})

	t.Run("matching surface with unknown legacy thread_id in JSON passes surface validation", func(t *testing.T) {
		// Plugin one release behind sending channel:"slack" and thread_id:"t1"
		// passes surface binding (reaches agent lookup -> 404 agent_not_found, not 400).
		rec := callInbound(`{"topic":"scion.project.99999999-9999-4999-8999-999999999999.agent.nonexistent.messages","surface":"slack","message":{"version":1,"sender":"user:a","msg":"hi","type":"instruction","channel":"slack","thread_id":"t1"}}`)
		assert.Equal(t, http.StatusNotFound, rec.Code, "plugin one release behind must not get 400; body=%s", rec.Body.String())
	})
}

func TestStructuredMessage_RecipientsAndObserverOnlyNotSerialized(t *testing.T) {
	msg := &messages.StructuredMessage{
		Version:      1,
		Sender:       "user:alice",
		Recipient:    "",
		Recipients:   "agent:a,agent:b",
		ObserverOnly: true,
		Msg:          "hello",
		Type:         messages.TypeInstruction,
	}
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	s := string(raw)
	assert.NotContains(t, s, `"recipients"`)
	assert.NotContains(t, s, `"observer_only"`)
	assert.NotContains(t, s, `"recipient"`)

	// Incoming JSON with recipients/observer_only is silently dropped by decoder.
	var decoded messages.StructuredMessage
	require.NoError(t, json.Unmarshal([]byte(`{"version":1,"sender":"user:alice","msg":"hi","type":"instruction","recipients":"agent:a,agent:b","observer_only":true,"thread_id":"legacy"}`), &decoded))
	assert.Empty(t, decoded.Recipients)
	assert.False(t, decoded.ObserverOnly)
}

// recordingSpokeBus records messages published to a named spoke for fan-out tests.
type recordingSpokeBus struct {
	msgs []*messages.StructuredMessage
}

func (r *recordingSpokeBus) Publish(_ context.Context, _ string, msg *messages.StructuredMessage) error {
	cp := *msg
	r.msgs = append(r.msgs, &cp)
	return nil
}

type p5dNoopSub struct{}

func (p5dNoopSub) Unsubscribe() error { return nil }

func (r *recordingSpokeBus) Subscribe(_ string, _ eventbus.EventHandler) (eventbus.Subscription, error) {
	return p5dNoopSub{}, nil
}
func (r *recordingSpokeBus) Close() error { return nil }

// TestChatAppThreadRef_EndToEnd_And_Validation covers required STEP 0 tests
// (a), (c), (d), and (e) for the temporary scion-chat-app shim.
// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
func TestChatAppThreadRef_EndToEnd_And_Validation(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Wire FanOutEventBus with both a googlechat spoke and a slack spoke.
	inproc := eventbus.NewInProcessEventBus(slog.Default())
	gchatSpoke := &recordingSpokeBus{}
	slackSpoke := &recordingSpokeBus{}
	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: eventbus.InProcessBusName, Bus: inproc},
		{Name: "googlechat", ChannelID: "googlechat", Bus: gchatSpoke},
		{Name: "slack", ChannelID: "slack", Bus: slackSpoke},
	}, slog.Default())
	wcsDB := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(wcsDB, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	proxy := NewMessageBrokerProxy(fanout, s, events, nil, slog.Default())
	srv.SetMessageBrokerProxy(proxy)
	srv.SetDispatcher(&brokerMockDispatcher{})

	proj := &store.Project{
		ID:      "33333333-3333-4333-8333-333333333333",
		Name:    "ChatApp Shim Project",
		Slug:    "chatapp-shim",
		OwnerID: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	rbID := "55555555-5555-4555-8555-555555555555"
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:      rbID,
		Name:    "test-rb",
		Slug:    "test-rb",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}))

	agent := &store.Agent{
		ID:              "44444444-4444-4444-8444-444444444444",
		Slug:            "gchat-bot",
		Name:            "gchat-bot",
		ProjectID:       proj.ID,
		RuntimeBrokerID: rbID,
		Phase:           "running",
		MessageMode:     store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	const gchatThread = "spaces/AAQAx/threads/t-e2e-1"

	// (a) End to end: user-auth inbound with thread_ref, then agent replies
	//     (by conversation and by user DM), fan-out delivers ONLY to googlechat.
	t.Run("e2e_inbound_and_outbound_fanout", func(t *testing.T) {
		inboundBody := map[string]interface{}{
			"thread_ref": gchatThread,
			"structured_message": map[string]interface{}{
				"version":   1,
				"sender":    "user:dev@localhost",
				"recipient": "agent:" + agent.Slug,
				"msg":       "hello from google chat thread",
				"type":      messages.TypeInstruction,
			},
		}
		raw, err := json.Marshal(inboundBody)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+agent.Slug+"/message", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "inbound body=%s", rec.Body.String())

		// Verify conversation created under canonical Phase-5 key.
		expectedKey, err := messaging.ThreadConversationExternalRef(proj.ID, gchatThread)
		require.NoError(t, err)
		conv, err := s.GetConversationByExternalRef(ctx, "native", expectedKey)
		require.NoError(t, err)
		require.Equal(t, "group", conv.Kind)

		// Verify reply affinity recorded to the registered googlechat spoke.
		affCh, err := wcs.GetLastChannel(ctx, DevUserID, proj.ID, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, "googlechat", affCh)

		// O2: verify stored inbound message row retains hub-derived channel provenance.
		storedMsgs, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: conv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.NotEmpty(t, storedMsgs.Items, "inbound chat-app message must be stored")
		assert.Equal(t, "googlechat", storedMsgs.Items[0].Channel,
			"TODO(#9690) shim must stamp hub-derived googlechat spoke channel on stored message")

		// 1. Agent replies by conversation_ref -> fan-out delivers to googlechat ONLY,
		//    carrying Conversation{Surface:"gchat", ExternalRef:gchatThread, Kind:"group"}.
		agentIdent := agentIdentityFor(agent.ID, proj.ID, ScopeAgentNotify)
		outConvBody, _ := json.Marshal(map[string]interface{}{
			"conversation_ref": "conv:" + conv.ID,
			"msg":              "reply in thread",
			"type":             messages.TypeInstruction,
		})
		outReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/outbound-message", bytes.NewReader(outConvBody))
		outReq = outReq.WithContext(contextWithIdentity(outReq.Context(), agentIdent))
		outRec := httptest.NewRecorder()
		srv.handleAgentOutboundMessage(outRec, outReq, agent.ID)
		require.Equal(t, http.StatusOK, outRec.Code, "outbound conv body=%s", outRec.Body.String())

		require.Len(t, gchatSpoke.msgs, 1, "googlechat spoke must receive conversation reply")
		assert.Empty(t, slackSpoke.msgs, "slack spoke must NOT receive googlechat reply")
		assert.Equal(t, "googlechat", gchatSpoke.msgs[0].Channel)
		require.NotNil(t, gchatSpoke.msgs[0].Conversation)
		assert.Equal(t, "gchat", gchatSpoke.msgs[0].Conversation.Surface)
		assert.Equal(t, gchatThread, gchatSpoke.msgs[0].Conversation.ExternalRef)
		assert.Equal(t, "group", gchatSpoke.msgs[0].Conversation.Kind)

		// (e) Other plugins ignore gchat-surface copies.
		for _, otherSurface := range []string{"slack", "discord", "teams", "telegram"} {
			assert.False(t, plugin.MatchesSurface(gchatSpoke.msgs[0], otherSurface),
				"plugin %q must ignore gchat copy", otherSurface)
		}

		// 2. Agent replies by user DM -> reply affinity delivers to googlechat ONLY.
		outDMBody, _ := json.Marshal(map[string]interface{}{
			"recipient": "user:dev@localhost",
			"msg":       "reply via DM",
			"type":      messages.TypeInstruction,
		})
		dmReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/outbound-message", bytes.NewReader(outDMBody))
		dmReq = dmReq.WithContext(contextWithIdentity(dmReq.Context(), agentIdent))
		dmRec := httptest.NewRecorder()
		srv.handleAgentOutboundMessage(dmRec, dmReq, agent.ID)
		require.Equal(t, http.StatusOK, dmRec.Code, "outbound dm body=%s", dmRec.Body.String())

		require.Len(t, gchatSpoke.msgs, 2, "googlechat spoke must receive affinity DM reply")
		assert.Empty(t, slackSpoke.msgs, "slack spoke must NOT receive googlechat DM reply")
		assert.Equal(t, "googlechat", gchatSpoke.msgs[1].Channel)
		require.NotNil(t, gchatSpoke.msgs[1].Conversation)
		assert.Equal(t, "native", gchatSpoke.msgs[1].Conversation.Surface)
		assert.Equal(t, "direct", gchatSpoke.msgs[1].Conversation.Kind)
		assert.Empty(t, gchatSpoke.msgs[1].Conversation.ExternalRef)
	})

	// (c) thread_ref rejected for non-user callers, combinations, bad format, and >1024 length.
	t.Run("thread_ref_validation_and_caller_restrictions", func(t *testing.T) {
		postRaw := func(ident Identity, body map[string]interface{}) *httptest.ResponseRecorder {
			raw, _ := json.Marshal(body)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(contextWithIdentity(req.Context(), ident))
			rec := httptest.NewRecorder()
			srv.handleAgentMessage(rec, req, agent.ID)
			return rec
		}

		baseMsg := map[string]interface{}{
			"version": 1, "sender": "user:dev@localhost", "recipient": "agent:" + agent.Slug,
			"msg": "hi", "type": messages.TypeInstruction,
		}

		assertThreadRefValidationError := func(t *testing.T, rec *httptest.ResponseRecorder, desc string) {
			t.Helper()
			require.Equal(t, http.StatusBadRequest, rec.Code, "%s: body=%s", desc, rec.Body.String())
			var errResp struct {
				Error struct {
					Code    string                 `json:"code"`
					Details map[string]interface{} `json:"details"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp), "%s: body=%s", desc, rec.Body.String())
			assert.Equal(t, ErrCodeValidationError, errResp.Error.Code, "%s: body=%s", desc, rec.Body.String())
			assert.Equal(t, "thread_ref", errResp.Error.Details["field"], "%s: body=%s", desc, rec.Body.String())
		}

		// Agent token refused.
		rec := postRaw(agentIdentityFor(agent.ID, proj.ID, ScopeAgentNotify), map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": baseMsg,
		})
		assertThreadRefValidationError(t, rec, "agent token")

		// Broker caller refused.
		rec = postRaw(NewBrokerIdentity("broker-1"), map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": baseMsg,
		})
		assertThreadRefValidationError(t, rec, "broker caller")

		// Visitor refused.
		rec = postRaw(NewVisitorIdentity("v-1", "https://iss", "sub", "v@example.com", "V"), map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": baseMsg,
		})
		assertThreadRefValidationError(t, rec, "visitor")

		// Delegated agent credential refused.
		delegated := &DelegatedAgentIdentity{
			agentID:           agent.ID,
			agentProjectID:    proj.ID,
			authorizingUserID: DevUserID,
		}
		rec = postRaw(delegated, map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": baseMsg,
		})
		assertThreadRefValidationError(t, rec, "delegated credential")

		userIdent := NewAuthenticatedUser(DevUserID, "dev@localhost", "Dev", "admin", "cli")

		// O1: combined with a REAL existing conversation_id refused by the
		// thread_ref mutual-exclusion guard (not by conversation lookup).
		existingConv := &store.Conversation{
			ID:          "77777777-7777-4777-8777-777777777777",
			ProjectID:   &proj.ID,
			Surface:     "native",
			Kind:        "group",
			ExternalRef: "thread:" + proj.ID + ":existing-real-conv",
			DisplayName: "Existing Real Conversation",
		}
		require.NoError(t, s.CreateConversation(ctx, existingConv))
		msgWithConv := map[string]interface{}{
			"version": 1, "sender": "user:dev@localhost", "recipient": "agent:" + agent.Slug,
			"msg": "hi", "type": messages.TypeInstruction, "conversation_id": existingConv.ID,
		}
		rec = postRaw(userIdent, map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": msgWithConv,
		})
		assertThreadRefValidationError(t, rec, "thread_ref + real conversation_id")

		// Combined with broker fields refused.
		rec = postRaw(userIdent, map[string]interface{}{
			"thread_ref": gchatThread, "surface": "slack", "structured_message": baseMsg,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "thread_ref + surface must be refused: %s", rec.Body.String())

		// Bad formats and over-length (>1024) refused.
		for _, bad := range []string{
			"dm:agent:" + agent.ID + ":user:" + DevUserID,
			"thread:" + proj.ID + ":spaces/AAQAx/threads/t1",
			"not-a-gchat-thread",
			"spaces/AAQAx/messages/m1",
			"spaces/../threads/t1",
			"spaces/AAQAx/threads/" + strings.Repeat("a", maxInboundConversationFieldLen),
		} {
			rec = postRaw(userIdent, map[string]interface{}{
				"thread_ref": bad, "structured_message": baseMsg,
			})
			assertThreadRefValidationError(t, rec, "bad thread_ref "+bad)
		}
	})

	// (d) Outbound translation: native group with spaces/... becomes gchat;
	//     webchat topics, DMs and other native rows stay surface:"native" with empty refs.
	t.Run("translateConversationForBroker_gchat_vs_native", func(t *testing.T) {
		gchatConv := &store.Conversation{
			Surface:     "native",
			Kind:        "group",
			ExternalRef: "thread:" + proj.ID + ":spaces/AAQAx/threads/t-99",
			DisplayName: "GChat Thread",
		}
		got := translateConversationForBroker(gchatConv)
		require.NotNil(t, got)
		assert.Equal(t, "gchat", got.Surface)
		assert.Equal(t, "spaces/AAQAx/threads/t-99", got.ExternalRef)
		assert.Equal(t, "group", got.Kind)

		for _, nativeConv := range []*store.Conversation{
			{Surface: "native", Kind: "group", ExternalRef: "thread:" + proj.ID + ":55555555-5555-4555-8555-555555555555", DisplayName: "#general"},
			{Surface: "native", Kind: "direct", ExternalRef: "dm:agent:" + agent.ID + ":user:" + DevUserID, DisplayName: "DM"},
			{Surface: "native", Kind: "group", ExternalRef: "arbitrary-native-ref", DisplayName: "Native Group"},
		} {
			res := translateConversationForBroker(nativeConv)
			require.NotNil(t, res)
			assert.Equal(t, "native", res.Surface)
			assert.Empty(t, res.ExternalRef, "no hub key may leak for %+v", nativeConv)
			assert.Empty(t, res.ParentRef)
		}
	})
}

// TestLegacyMessageField_CaseVariants_NoSideEffects pins R1: case-folded JSON
// keys ("Channel", "CHANNEL", "Plain", "Thread_ID", "thread_ID",
// "Observer_Only", "Structured_Message", and duplicate-key mixes) must return
// 400 legacy_message_field on every ingress endpoint AND store zero message rows.
func TestLegacyMessageField_CaseVariants_NoSideEffects(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID:      "88888888-8888-4888-8888-888888888888",
		Name:    "Case Variant Project",
		Slug:    "case-variant",
		OwnerID: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	rbID := "99999999-9999-4999-8999-999999999999"
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:      rbID,
		Name:    "case-rb",
		Slug:    "case-rb",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}))
	agent := &store.Agent{
		ID:              "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		Slug:            "case-agent",
		Name:            "case-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: rbID,
		Phase:           "running",
		MessageMode:     store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	srv.SetDispatcher(&brokerMockDispatcher{})

	assertLegacy400AndNoRows := func(t *testing.T, rec *httptest.ResponseRecorder, wantField string) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
		var errResp struct {
			Error struct {
				Code    string                 `json:"code"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp), "body=%s", rec.Body.String())
		assert.Equal(t, ErrCodeLegacyMessageField, errResp.Error.Code, "body=%s", rec.Body.String())
		assert.Equal(t, wantField, errResp.Error.Details["field"], "body=%s", rec.Body.String())

		rows, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		assert.Empty(t, rows.Items, "rejected request must not persist any message row")
	}

	agentMsgBodies := []struct {
		name      string
		body      string
		wantField string
	}{
		{"Channel_nested", `{"structured_message":{"version":1,"sender":"user:dev@localhost","recipient":"agent:case-agent","msg":"hi","type":"instruction","Channel":"bogus-spoke"}}`, "channel"},
		{"CHANNEL_top", `{"CHANNEL":"slack","structured_message":{"version":1,"msg":"hi"}}`, "channel"},
		{"dup_channel_empty_then_Channel", `{"structured_message":{"version":1,"msg":"hi","channel":"","Channel":"bogus-spoke"}}`, "channel"},
		{"Plain_top", `{"Plain":true,"structured_message":{"version":1,"msg":"hi"}}`, "plain"},
		{"PLAIN_nested", `{"Structured_Message":{"version":1,"msg":"hi","PLAIN":true}}`, "plain"},
		{"Thread_ID_nested", `{"structured_message":{"version":1,"msg":"hi","Thread_ID":"dm:bogus"}}`, "thread_id"},
		{"thread_id_nested_with_trailing_bytes", `{"structured_message":{"version":1,"msg":"hi","thread_id":"t-trailing"}} trailing`, "thread_id"},
		{"thread_ID_top", `{"thread_ID":"t-1","structured_message":{"version":1,"msg":"hi"}}`, "thread_id"},
		{"Observer_Only_nested", `{"structured_message":{"version":1,"msg":"hi","Observer_Only":true}}`, "observer_only"},
	}

	// 1. POST /api/v1/agents/{id}/message
	for _, tc := range agentMsgBodies {
		t.Run("agent_message/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			assertLegacy400AndNoRows(t, rec, tc.wantField)
		})
	}

	// 2. POST /api/v1/projects/{projectId}/agents/{id}/message
	for _, tc := range agentMsgBodies {
		t.Run("project_agent_message/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+agent.Slug+"/message", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			assertLegacy400AndNoRows(t, rec, tc.wantField)
		})
	}

	// 3. POST /api/v1/agents/{id}/outbound-message
	agentIdent := agentIdentityFor(agent.ID, proj.ID, ScopeAgentNotify)
	outboundCases := []struct {
		name      string
		body      string
		wantField string
	}{
		{"Channel", `{"recipient":"user:dev@localhost","msg":"hi","Channel":"slack"}`, "channel"},
		{"CHANNEL", `{"recipient":"user:dev@localhost","msg":"hi","CHANNEL":"discord"}`, "channel"},
		{"Thread_ID", `{"recipient":"user:dev@localhost","msg":"hi","Thread_ID":"dm:bogus"}`, "thread_id"},
		{"thread_ID", `{"recipient":"user:dev@localhost","msg":"hi","thread_ID":"t-1"}`, "thread_id"},
	}
	for _, tc := range outboundCases {
		t.Run("outbound/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/outbound-message", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(contextWithIdentity(req.Context(), agentIdent))
			rec := httptest.NewRecorder()
			srv.handleAgentOutboundMessage(rec, req, agent.ID)
			assertLegacy400AndNoRows(t, rec, tc.wantField)
		})
	}

	// 4. POST /api/v1/projects/{projectId}/broadcast
	broadcastCases := []struct {
		name      string
		body      string
		wantField string
	}{
		{"Channel", `{"structured_message":{"version":1,"msg":"hi","Channel":"slack"}}`, "channel"},
		{"Plain", `{"Structured_Message":{"version":1,"msg":"hi","Plain":true}}`, "plain"},
		{"Thread_ID", `{"structured_message":{"version":1,"msg":"hi","Thread_ID":"t-1"}}`, "thread_id"},
		{"Observer_Only", `{"structured_message":{"version":1,"msg":"hi","Observer_Only":true}}`, "observer_only"},
	}
	for _, tc := range broadcastCases {
		t.Run("broadcast/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/broadcast", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			assertLegacy400AndNoRows(t, rec, tc.wantField)
		})
	}

	// 5. Scheduled payload validation (case variants rejected; Plain:true still allowed per D4).
	t.Run("scheduled_payload_case_variants", func(t *testing.T) {
		for _, tc := range []struct {
			payload   string
			wantField string
		}{
			{`{"agentName":"case-agent","message":"hi","Channel":"slack"}`, "channel"},
			{`{"agentName":"case-agent","message":"hi","Thread_ID":"t-1"}`, "thread_id"},
			{`{"agentName":"case-agent","message":"hi","Observer_Only":true}`, "observer_only"},
		} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/scheduled-events", nil)
			ok := srv.validateAndRejectScheduledPayload(rec, req, "message", tc.payload)
			assert.False(t, ok)
			assertLegacy400AndNoRows(t, rec, tc.wantField)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/scheduled-events", nil)
		assert.True(t, srv.validateAndRejectScheduledPayload(rec, req, "message",
			`{"agentName":"case-agent","message":"hi","Plain":true}`))
	})
}

// TestBrokerInboundSurfaceBinding_FailClosedAndPluginLabel pins R2 (fail closed
// with 503 on GetRuntimeBroker store error) and C1(b) (refuse runtime-broker
// credentials without pluginBrokerLabel with 403) on both /broker/inbound and
// /broker/inbound/routed.
func TestBrokerInboundSurfaceBinding_FailClosedAndPluginLabel(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	_, brokerFault := installBrokerReadFault(t, srv)

	proj := &store.Project{
		ID:      "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		Name:    "Inbound Guard Project",
		Slug:    "inbound-guard",
		OwnerID: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Plugin-labelled broker (discord).
	pluginBroker := &store.RuntimeBroker{
		ID:      "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		Name:    "plugin-discord",
		Slug:    "plugin-discord",
		Status:  store.BrokerStatusOnline,
		Labels:  map[string]string{pluginBrokerLabel: "discord"},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, pluginBroker))

	// Non-plugin runtime broker (no pluginBrokerLabel).
	runtimeBroker := &store.RuntimeBroker{
		ID:      "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
		Name:    "runtime-only",
		Slug:    "runtime-only",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, runtimeBroker))

	agent := &store.Agent{
		ID:              "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee",
		Slug:            "guard-bot",
		Name:            "guard-bot",
		ProjectID:       proj.ID,
		RuntimeBrokerID: runtimeBroker.ID,
		Phase:           "running",
		MessageMode:     store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	inboundBody := `{"topic":"scion.project.` + proj.ID + `.agent.` + agent.Slug + `.messages","surface":"slack","external_ref":"C123","message":{"version":1,"sender":"user:dev@localhost","recipient":"agent:` + agent.Slug + `","msg":"hi","type":"instruction"}}`
	routedBody := `{"project_id":"` + proj.ID + `","surface":"slack","external_ref":"C123","external_chat_id":"C123","message":{"version":1,"sender":"user:dev@localhost","msg":"hi","type":"instruction"}}`

	// C1(b): runtime-broker credential without pluginBrokerLabel must be refused with 403.
	t.Run("C1b_unlabelled_runtime_broker_refused_403", func(t *testing.T) {
		for _, ep := range []struct {
			name string
			path string
			body string
			call func(w http.ResponseWriter, r *http.Request)
		}{
			{"inbound", "/api/v1/broker/inbound", inboundBody, srv.handleBrokerInbound},
			{"routed", "/api/v1/broker/inbound/routed", routedBody, srv.handleBrokerInboundRouted},
		} {
			req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(ep.body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(contextWithIdentity(req.Context(), NewBrokerIdentity(runtimeBroker.ID)))
			rec := httptest.NewRecorder()
			ep.call(rec, req)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: body=%s", ep.name, rec.Body.String())
			assert.Contains(t, rec.Body.String(), ErrCodeForbidden, "%s: body=%s", ep.name, rec.Body.String())
		}

		rows, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		assert.Empty(t, rows.Items, "unlabelled broker refusal must not persist any message row")
	})

	// R2: store fault during GetRuntimeBroker must fail closed with 503 on both endpoints.
	t.Run("R2_store_fault_fails_closed_503", func(t *testing.T) {
		brokerFault.Arm()

		for _, ep := range []struct {
			name string
			path string
			body string
			call func(w http.ResponseWriter, r *http.Request)
		}{
			{"inbound", "/api/v1/broker/inbound", inboundBody, srv.handleBrokerInbound},
			{"routed", "/api/v1/broker/inbound/routed", routedBody, srv.handleBrokerInboundRouted},
		} {
			req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(ep.body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(contextWithIdentity(req.Context(), NewBrokerIdentity(pluginBroker.ID)))
			rec := httptest.NewRecorder()
			ep.call(rec, req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s: body=%s", ep.name, rec.Body.String())
			assert.Contains(t, rec.Body.String(), ErrCodeUnavailable, "%s: body=%s", ep.name, rec.Body.String())
		}

		rows, err := s.ListMessages(ctx, store.MessageFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		assert.Empty(t, rows.Items, "store-fault refusal must not persist any message row")
	})
}

// TestPublishUserMessage_WebDMFanOut_DirectOnly pins C2: when storeMsg.ThreadID
// is empty, the web SSE DM fan-out (user.<id>.chat.dm) fires ONLY for
// kind="direct" conversations and never for kind="group" conversations.
func TestPublishUserMessage_WebDMFanOut_DirectOnly(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	const userID = "u-c2-test"
	const agentID = "a-c2-test"
	ch, unsub := pub.Subscribe("user." + userID + ".chat.dm")
	defer unsub()

	msg := &store.Message{
		ID:             "m-group-1",
		ProjectID:      "p-c2",
		ConversationID: "conv-group-1",
		Channel:        "web",
		Sender:         "user:alice@example.com",
		SenderID:       userID,
		Recipient:      "agent:bot",
		RecipientID:    agentID,
		AgentID:        agentID,
		Msg:            "group post",
		Type:           messages.TypeInstruction,
	}

	// Group conversation post: must NOT fan out to user.<id>.chat.dm.
	pub.PublishUserMessage(context.Background(), msg, nil, nil, WithChatConversationKind("group"))
	select {
	case evt := <-ch:
		t.Fatalf("unexpected DM SSE event published for group conversation: %+v", evt)
	case <-time.After(50 * time.Millisecond):
	}

	// Direct conversation post: MUST fan out to user.<id>.chat.dm.
	dmMsg := *msg
	dmMsg.ID = "m-direct-1"
	dmMsg.ConversationID = "conv-direct-1"
	pub.PublishUserMessage(context.Background(), &dmMsg, nil, nil, WithChatConversationKind("direct"))
	select {
	case evt := <-ch:
		assert.Equal(t, "user."+userID+".chat.dm", evt.Subject)
	case <-time.After(time.Second):
		t.Fatal("expected DM SSE event for direct conversation, got none")
	}
}
