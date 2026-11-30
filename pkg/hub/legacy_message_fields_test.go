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

		// Agent token refused.
		rec := postRaw(agentIdentityFor(agent.ID, proj.ID, ScopeAgentNotify), map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": baseMsg,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "agent token must be refused: %s", rec.Body.String())

		// Broker caller refused.
		rec = postRaw(NewBrokerIdentity("broker-1"), map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": baseMsg,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "broker caller must be refused: %s", rec.Body.String())

		// Visitor refused.
		rec = postRaw(NewVisitorIdentity("v-1", "https://iss", "sub", "v@example.com", "V"), map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": baseMsg,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "visitor must be refused: %s", rec.Body.String())

		// Delegated agent credential refused.
		delegated := &DelegatedAgentIdentity{
			agentID:           agent.ID,
			agentProjectID:    proj.ID,
			authorizingUserID: DevUserID,
		}
		rec = postRaw(delegated, map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": baseMsg,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "delegated credential must be refused: %s", rec.Body.String())

		userIdent := NewAuthenticatedUser(DevUserID, "dev@localhost", "Dev", "admin", "cli")

		// Combined with conversation_id refused.
		msgWithConv := map[string]interface{}{
			"version": 1, "sender": "user:dev@localhost", "recipient": "agent:" + agent.Slug,
			"msg": "hi", "type": messages.TypeInstruction, "conversation_id": "conv-123",
		}
		rec = postRaw(userIdent, map[string]interface{}{
			"thread_ref": gchatThread, "structured_message": msgWithConv,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "thread_ref + conversation_id must be refused")

		// Combined with broker fields refused.
		rec = postRaw(userIdent, map[string]interface{}{
			"thread_ref": gchatThread, "surface": "slack", "structured_message": baseMsg,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "thread_ref + surface must be refused")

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
			assert.Equal(t, http.StatusBadRequest, rec.Code, "bad thread_ref %q must be refused", bad)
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
