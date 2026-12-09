//go:build !no_sqlite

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

package hub

// Tests for ptone/scion#1820: agent→agent messages to a non-running agent
// must not be silently dropped while marked "dispatched".

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Admission gate: deliverToAgent (pub/sub, conversation, group delivery)
// ---------------------------------------------------------------------------

func TestDeliverToAgent_RejectsNonRunningAgent(t *testing.T) {
	for _, phase := range []string{"stopped", "suspended", "error", "provisioning", "starting", "stopping"} {
		t.Run(phase, func(t *testing.T) {
			s := newBrokerTestStore(t)
			projectID := setupBrokerTestProject(t, s)
			sender := setupBrokerTestAgent(t, s, projectID, "sender-agent", "running")
			target := setupBrokerTestAgent(t, s, projectID, "target-agent", phase)

			events := NewChannelEventPublisher()
			defer events.Close()
			b := eventbus.NewInProcessEventBus(slog.Default())
			defer func() { _ = b.Close() }()
			dispatcher := &brokerMockDispatcher{}
			proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())

			msg := messages.NewInstruction("agent:sender-agent", "agent:target-agent", "hello")
			msg.SenderID = sender.ID
			msg.RecipientID = target.ID
			proxy.deliverToAgent(context.Background(), projectID, target.Slug, msg)

			// Nothing may be dispatched to the target and nothing persisted
			// for it — no silent "dispatched" row.
			for _, d := range dispatcher.getMessages() {
				assert.NotEqual(t, target.Slug, d.agentSlug, "message must not be dispatched to a %s agent", phase)
			}
			rows, err := s.ListMessages(context.Background(), store.MessageFilter{AgentID: target.ID}, store.ListOptions{})
			require.NoError(t, err)
			assert.Empty(t, rows.Items, "no message row may be persisted for a %s agent", phase)

			// The agent sender is told, mirroring the 409 a human sender gets.
			var notice *brokerDispatchedMsg
			for _, d := range dispatcher.getMessages() {
				if d.agentSlug == sender.Slug {
					d := d
					notice = &d
				}
			}
			require.NotNil(t, notice, "agent sender must receive a DELIVERY_FAILED notice")
			assert.Equal(t, "DELIVERY_FAILED", notice.structured.Status)
			assert.Contains(t, notice.msg, "target-agent")
		})
	}
}

func TestDeliverToAgent_RunningAgentCarriesMessageID(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	target := setupBrokerTestAgent(t, s, projectID, "target-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()
	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()
	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())

	msg := messages.NewInstruction("user:alice", "agent:target-agent", "hello")
	msg.SenderID = tid("user-alice")
	msg.RecipientID = target.ID
	proxy.deliverToAgent(context.Background(), projectID, target.Slug, msg)

	dispatched := dispatcher.getMessages()
	require.Len(t, dispatched, 1)
	rows, err := s.ListMessages(context.Background(), store.MessageFilter{AgentID: target.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, rows.Items, 1)
	assert.Equal(t, rows.Items[0].ID, dispatched[0].messageID,
		"dispatch must carry the persisted message ID so broker failures can be reported")
}

// ---------------------------------------------------------------------------
// Honest dispatch state: broker-reported buffered delivery failures
// ---------------------------------------------------------------------------

func postMessageFailures(t *testing.T, srv *Server, brokerID string, identityBrokerID string, failures ...messageDeliveryFailure) (*httptest.ResponseRecorder, messageDeliveryFailuresResponse) {
	t.Helper()
	body, err := json.Marshal(messageDeliveryFailuresRequest{Failures: failures})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/message-failures", bytes.NewReader(body))
	if identityBrokerID != "" {
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(identityBrokerID)))
	}
	rr := httptest.NewRecorder()
	srv.handleRuntimeBrokerByIDInternal(rr, req, brokerID, "message-failures")
	var resp messageDeliveryFailuresResponse
	if rr.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	}
	return rr, resp
}

// TestBufferedFlushFailure_MarksAgentDMFailed covers the full hub-side path:
// an agent DM is accepted and marked dispatched (the broker answered 200
// after buffering), then the broker's buffer flush fails and it reports the
// message ID back. The row must end up "failed", and the sending agent is
// told.
func TestBufferedFlushFailure_MarksAgentDMFailed(t *testing.T) {
	srv, s, _, sender, target, _, dispatcher := deliverySetup(t)
	ctx := context.Background()

	result, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "will be lost in buffer"))
	require.Nil(t, dmErr)
	calls := dispatcher.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, result.MessageID, calls[0].MessageID,
		"ExecuteAgentDM must carry the persisted message ID to the broker")

	row, err := s.GetMessage(ctx, result.MessageID)
	require.NoError(t, err)
	require.Equal(t, store.MessageDispatchDispatched, row.DispatchState)

	// Wire a broker proxy so the sender notice can be observed.
	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()
	events := NewChannelEventPublisher()
	defer events.Close()
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default()))

	rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
		MessageID: result.MessageID,
		AgentID:   target.Slug,
		ProjectID: target.ProjectID,
		Reason:    "broker delivery failed: agent 'delivery-target' not found or not running",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 1, resp.Marked)

	row, err = s.GetMessage(ctx, result.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, row.DispatchState,
		"a buffered flush failure must leave the row failed, not dispatched")
	require.NotNil(t, row.DispatchFailureReason)
	assert.Contains(t, *row.DispatchFailureReason, "not found or not running")

	var notice *dispatchCall
	for _, c := range dispatcher.getCalls() {
		if c.Agent.ID == sender.ID {
			c := c
			notice = &c
		}
	}
	require.NotNil(t, notice, "sending agent must be notified of the failure")
	assert.Equal(t, "DELIVERY_FAILED", notice.StructuredMessage.Status)
	assert.Empty(t, notice.MessageID, "the notice itself must not be reportable (no feedback loop)")
}

// TestBufferedFlushFailure_NotifiesUserSender covers ptone/scion#1866: a
// human sender has no terminal for a DELIVERY_FAILED notice to be injected
// into (unlike the agent-sender path above), so the fix re-publishes the
// message with its updated dispatch state so a connected browser gets the
// "Failed" delivery badge live instead of only on next reload.
func TestBufferedFlushFailure_NotifiesUserSender(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := setupBrokerTestProject(t, s)
	target := setupBrokerTestAgent(t, s, projectID, "target-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()
	srv.SetEventPublisher(events)

	sub, unsubscribe := events.Subscribe("agent." + target.ID + ".message")
	defer unsubscribe()

	msgID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:            msgID,
		ProjectID:     projectID,
		Sender:        "user:alice",
		SenderID:      tid("user-alice"),
		Recipient:     "agent:" + target.Slug,
		RecipientID:   target.ID,
		Msg:           "hello from alice",
		Type:          "instruction",
		AgentID:       target.ID,
		CreatedAt:     time.Now(),
		DispatchState: store.MessageDispatchDispatched,
	}))

	rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
		MessageID: msgID,
		Reason:    "docker ps failed: exit status 1",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 1, resp.Marked)

	select {
	case evt := <-sub:
		var payload UserMessageEvent
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		assert.Equal(t, msgID, payload.ID)
		assert.Equal(t, store.MessageDispatchFailed, payload.DispatchState,
			"the user sender's browser must be pushed the updated dispatch state live")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a live delivery-failure event for the user sender")
	}

	row, err := s.GetMessage(ctx, msgID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, row.DispatchState)
	require.NotNil(t, row.DispatchFailureReason)
	assert.Contains(t, *row.DispatchFailureReason, "docker ps failed")
}

// A broker-supplied reason is untrusted: it is bounded in size and stripped
// of terminal control sequences before being stored or echoed into the
// sender's terminal (which may run on a different broker).
func TestBufferedFlushFailure_SanitizesHostileReason(t *testing.T) {
	srv, s, _, sender, target, _, dispatcher := deliverySetup(t)
	ctx := context.Background()

	result, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "hostile reason"))
	require.Nil(t, dmErr)

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()
	events := NewChannelEventPublisher()
	defer events.Close()
	srv.SetMessageBrokerProxy(NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default()))

	hostile := "boom\x1b]0;pwned\x07\x1b[2J\x00\r\nnext" + strings.Repeat("A", 10*1024)
	rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
		MessageID: result.MessageID,
		Reason:    hostile,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, 1, resp.Marked)

	row, err := s.GetMessage(ctx, result.MessageID)
	require.NoError(t, err)
	require.NotNil(t, row.DispatchFailureReason)
	stored := *row.DispatchFailureReason
	assert.LessOrEqual(t, len(stored), maxFailureReasonBytes)
	assert.True(t, strings.HasPrefix(stored, "boom]0;pwned[2J  next"), "got %q", stored[:32])
	assertNoControlChars(t, stored)

	var notice *dispatchCall
	for _, c := range dispatcher.getCalls() {
		if c.Agent.ID == sender.ID {
			c := c
			notice = &c
		}
	}
	require.NotNil(t, notice)
	assert.Less(t, len(notice.StructuredMessage.Msg), 2*maxFailureReasonBytes)
	assertNoControlChars(t, notice.StructuredMessage.Msg)
}

func assertNoControlChars(t *testing.T, s string) {
	t.Helper()
	for _, r := range s {
		if r == '\n' {
			continue // notice formatting may add its own line breaks
		}
		require.False(t, unicode.IsControl(r), "unexpected control character %U in %q", r, s)
	}
}

func TestSanitizeFailureReason(t *testing.T) {
	cases := map[string]string{
		"":                       "",
		"plain reason":           "plain reason",
		"a\x1b[31mred\x1b[0m":    "a[31mred[0m",
		"bell\x07nul\x00del\x7f": "bellnuldel",
		"c1\u009bcsi":            "c1csi",
		"line1\r\nline2\ttab":    "line1  line2 tab",
		"  \n trimmed \r ":       "trimmed",
		"bad\xffutf8":            "badutf8",
		// Format characters (Cf) are removed.
		"evil\u202etxt.exe":           "eviltxt.exe", // RLO
		"a\u202ab\u202cc":             "abc",         // RLE ... PDF
		"iso\u2066late\u2069d":        "isolated",    // LRI ... PDI
		"zero\u200bwidth\u200d\u2060": "zerowidth",   // ZWSP, ZWJ, WJ
		"\ufeffbom":                   "bom",         // BOM
		"soft\u00adhyphen":            "softhyphen",
		// Line and paragraph separators (Zl, Zp) break lines like LF does.
		"line\u2028sep\u2029para": "line sep para",
		"nel\u0085line":           "nel line",
	}
	for in, want := range cases {
		assert.Equal(t, want, sanitizeFailureReason(in), "input %q", in)
	}

	// Multi-megabyte input is bounded; a rune split by the pre-cut is dropped.
	huge := "x" + strings.Repeat("é", 2<<20)
	got := sanitizeFailureReason(huge)
	assert.LessOrEqual(t, len(got), maxFailureReasonBytes)
	assert.True(t, utf8.ValidString(got))
	assert.True(t, strings.HasPrefix(got, "xé"))

	// Dropped runes ahead of the real text do not push it out of the
	// scanned window (msgb-rev-3 round 2, finding 4).
	padded := strings.Repeat("\u200b", 1000) + "real broker reason"
	assert.Equal(t, "real broker reason", sanitizeFailureReason(padded))

	long := strings.Repeat("é", maxFailureReasonBytes) // 2 bytes per rune
	got = sanitizeFailureReason(long)
	assert.LessOrEqual(t, len(got), maxFailureReasonBytes)
	assert.True(t, utf8.ValidString(got), "truncation must respect rune boundaries")
}

func TestHandleBrokerMessageFailures_RejectsOtherIdentities(t *testing.T) {
	srv, _, _, sender, target, _, _ := deliverySetup(t)
	result, dmErr := srv.ExecuteAgentDM(context.Background(), deliveryDMInput(sender, target, "x"))
	require.Nil(t, dmErr)
	f := messageDeliveryFailure{MessageID: result.MessageID}

	// No identity.
	rr, _ := postMessageFailures(t, srv, target.RuntimeBrokerID, "", f)
	assert.Equal(t, http.StatusForbidden, rr.Code)

	// A different broker's identity for this broker's endpoint.
	rr, _ = postMessageFailures(t, srv, target.RuntimeBrokerID, tid("some-other-broker"), f)
	assert.Equal(t, http.StatusForbidden, rr.Code)
}

func TestHandleBrokerMessageFailures_IgnoresUnownedAndTerminalRows(t *testing.T) {
	srv, s, _, sender, target, _, _ := deliverySetup(t)
	ctx := context.Background()

	result, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "owned-by-other-broker"))
	require.Nil(t, dmErr)

	// A second broker that does not host the recipient cannot fail its rows.
	otherBroker := tid("other-broker")
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: otherBroker, Name: "other-broker", Slug: "other-broker", Status: store.BrokerStatusOnline,
	}))
	rr, resp := postMessageFailures(t, srv, otherBroker, otherBroker, messageDeliveryFailure{MessageID: result.MessageID})
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 0, resp.Marked)
	assert.Equal(t, 1, resp.Ignored)
	row, err := s.GetMessage(ctx, result.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, row.DispatchState)

	// Unknown IDs are ignored.
	rr, resp = postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID,
		messageDeliveryFailure{MessageID: api.NewUUID()}, messageDeliveryFailure{})
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 0, resp.Marked)
	assert.Equal(t, 2, resp.Ignored)

	// Already-failed rows keep their original reason.
	require.NoError(t, s.MarkMessageFailed(ctx, result.MessageID, "original reason"))
	rr, resp = postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID,
		messageDeliveryFailure{MessageID: result.MessageID, Reason: "late report"})
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 0, resp.Marked)
	row, err = s.GetMessage(ctx, result.MessageID)
	require.NoError(t, err)
	require.NotNil(t, row.DispatchFailureReason)
	assert.Equal(t, "original reason", *row.DispatchFailureReason)
}

func TestHandleBrokerMessageFailures_RejectsOversizedReport(t *testing.T) {
	srv, _, _, _, target, _, _ := deliverySetup(t)
	failures := make([]messageDeliveryFailure, maxMessageFailuresPerReport+1)
	for i := range failures {
		failures[i] = messageDeliveryFailure{MessageID: api.NewUUID()}
	}
	rr, _ := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, failures...)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestDispatchMessageIDContext(t *testing.T) {
	ctx := context.Background()
	assert.Empty(t, dispatchMessageIDFromContext(ctx))
	assert.Equal(t, ctx, withDispatchMessageID(ctx, ""), "empty ID must not wrap the context")
	assert.Equal(t, "m-1", dispatchMessageIDFromContext(withDispatchMessageID(ctx, "m-1")))
}

// Guard: the wire builders must include message_id only when the context
// carries one. Exercised through brokerHTTPTransport against a stub broker.
func TestBrokerHTTPTransport_MessageAgentCarriesMessageID(t *testing.T) {
	var bodies []map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		bodies = append(bodies, m)
		w.WriteHeader(http.StatusOK)
	}))
	defer stub.Close()

	tr := newBrokerHTTPTransport(false, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, tr.MessageAgent(ctx, "b1", stub.URL, "a1", "p1", "hi", false, nil))
	require.NoError(t, tr.MessageAgent(withDispatchMessageID(ctx, "msg-123"), "b1", stub.URL, "a1", "p1", "hi", false, nil))
	require.Len(t, bodies, 2)
	_, has := bodies[0]["message_id"]
	assert.False(t, has, "message_id must be omitted without a dispatch message ID")
	assert.Equal(t, "msg-123", bodies[1]["message_id"])
}

func TestAgentUsesConduitDelivery_BrokerResolution(t *testing.T) {
	srv, s, _, _, _, _, _ := deliverySetup(t)
	ctx := context.Background()

	t.Run("nil RuntimeTarget on profile broker with empty or unmatched profiles does not panic", func(t *testing.T) {
		emptyBrokerID := tid("conduit-rt-empty-broker")
		require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID:     emptyBrokerID,
			Name:   "empty-broker",
			Slug:   "empty-broker",
			Status: store.BrokerStatusOnline,
		}))
		assert.False(t, srv.agentUsesConduitDelivery(ctx, &store.Agent{
			ID:              tid("conduit-rt-empty-agent"),
			RuntimeBrokerID: emptyBrokerID,
		}))
	})

	t.Run("flat Cloud Run broker uses canonical flatCloudRunBroker check", func(t *testing.T) {
		flatCRID := tid("conduit-rt-flat-cr")
		require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID:     flatCRID,
			Name:   "flat-cr",
			Slug:   "flat-cr",
			Status: store.BrokerStatusOnline,
			RuntimeTarget: &api.RuntimeTargetDescriptor{
				ID:   tid("t-flat-cr"),
				Type: "cloudrun",
			},
		}))
		assert.True(t, srv.agentUsesConduitDelivery(ctx, &store.Agent{
			ID:              tid("conduit-rt-flat-cr-agent"),
			RuntimeBrokerID: flatCRID,
		}))

		nonCanonicalID := tid("conduit-rt-flat-noncanon")
		require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID:     nonCanonicalID,
			Name:   "flat-noncanon",
			Slug:   "flat-noncanon",
			Status: store.BrokerStatusOnline,
			RuntimeTarget: &api.RuntimeTargetDescriptor{
				ID:   tid("t-flat-noncanon"),
				Type: "CloudRun",
			},
		}))
		assert.False(t, srv.agentUsesConduitDelivery(ctx, &store.Agent{
			ID:              tid("conduit-rt-flat-noncanon-agent"),
			RuntimeBrokerID: nonCanonicalID,
		}))
	})

	t.Run("mixed-profile broker falls back to DefaultProfile", func(t *testing.T) {
		mixedID := tid("conduit-rt-mixed-broker")
		require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID:             mixedID,
			Name:           "mixed-broker",
			Slug:           "mixed-broker",
			Status:         store.BrokerStatusOnline,
			DefaultProfile: "cr-default",
			Profiles: []store.BrokerProfile{
				{Name: "docker-local", Type: "docker", Available: true},
				{Name: "cr-default", Type: "cloudrun", Available: true},
			},
		}))
		assert.True(t, srv.agentUsesConduitDelivery(ctx, &store.Agent{
			ID:              tid("conduit-rt-mixed-agent"),
			RuntimeBrokerID: mixedID,
		}))
	})
}

func postMessageReport(t *testing.T, srv *Server, pathBrokerID, callerBrokerID string, req messageDeliveryFailuresRequest) (*httptest.ResponseRecorder, messageDeliveryFailuresResponse) {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+pathBrokerID+"/message-failures", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	if callerBrokerID != "" {
		httpReq = httpReq.WithContext(contextWithBrokerIdentity(httpReq.Context(), NewBrokerIdentity(callerBrokerID)))
	}
	rr := httptest.NewRecorder()
	srv.handleRuntimeBrokerByIDInternal(rr, httpReq, pathBrokerID, "message-failures")
	var resp messageDeliveryFailuresResponse
	if rr.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	}
	return rr, resp
}

func TestHandleBrokerMessageFailures_Deliveries(t *testing.T) {
	t.Run("owner_broker_marks_delivered_and_publishes_live_SSE_for_human_sender", func(t *testing.T) {
		srv, s, _, _, target, _, _ := deliverySetup(t)
		ctx := context.Background()

		ev := NewChannelEventPublisher()
		defer ev.Close()
		srv.SetEventPublisher(ev)
		ch, unsub := ev.Subscribe("agent." + target.ID + ".message")
		defer unsub()

		msgID := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     target.ProjectID,
			Sender:        "user:alice@example.com",
			SenderID:      "user-sender-1",
			Recipient:     "agent:" + target.Slug,
			RecipientID:   target.ID,
			Msg:           "hello agent",
			Type:          messages.TypeInstruction,
			AgentID:       target.ID,
			DispatchState: store.MessageDispatchDispatched,
		}))

		rr, resp := postMessageReport(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailuresRequest{
			Failures:   []messageDeliveryFailure{},
			Deliveries: []messageDeliveryConfirmation{{MessageID: msgID, AgentID: target.ID, ProjectID: target.ProjectID}},
		})
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 1, resp.Delivered)
		assert.Equal(t, 0, resp.Marked)
		assert.Equal(t, 0, resp.Ignored)

		row, err := s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDelivered, row.DispatchState)

		select {
		case evt := <-ch:
			var payload UserMessageEvent
			require.NoError(t, json.Unmarshal(evt.Data, &payload))
			assert.Equal(t, msgID, payload.ID)
			assert.Equal(t, store.MessageDispatchDelivered, payload.DispatchState)
		case <-time.After(2 * time.Second):
			t.Fatal("expected live SSE event for delivered message")
		}

		// Repeat delivery report is idempotent (ignored, no duplicate SSE).
		rr, resp = postMessageReport(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailuresRequest{
			Deliveries: []messageDeliveryConfirmation{{MessageID: msgID}},
		})
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 0, resp.Delivered)
		assert.Equal(t, 1, resp.Ignored)
	})

	t.Run("foreign_broker_delivery_report_ignored", func(t *testing.T) {
		srv, s, project, sender, target, _, _ := deliverySetup(t)
		ctx := context.Background()

		result, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "owned-by-other"))
		require.Nil(t, dmErr)

		otherBroker := tid("foreign-delivery-broker")
		require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID: otherBroker, Name: "foreign-broker", Slug: "foreign-broker", Status: store.BrokerStatusOnline,
		}))
		// Give the foreign broker its own agent and send that agent's ID in
		// the request body to pin that ownership uses the stored
		// msg.RecipientID rather than trusting the body's agentId/projectId.
		foreignAgent := &store.Agent{
			ID:              tid("foreign-owned-agent"),
			Slug:            "foreign-owned-agent",
			Name:            "foreign-owned-agent",
			ProjectID:       project.ID,
			RuntimeBrokerID: otherBroker,
			Phase:           "running",
		}
		require.NoError(t, s.CreateAgent(ctx, foreignAgent))

		rr, resp := postMessageReport(t, srv, otherBroker, otherBroker, messageDeliveryFailuresRequest{
			Deliveries: []messageDeliveryConfirmation{{
				MessageID: result.MessageID,
				AgentID:   foreignAgent.ID,
				ProjectID: foreignAgent.ProjectID,
			}},
		})
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 0, resp.Delivered)
		assert.Equal(t, 1, resp.Ignored)

		row, err := s.GetMessage(ctx, result.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDispatched, row.DispatchState)
	})

	t.Run("non_agent_recipient_delivery_report_ignored", func(t *testing.T) {
		srv, s, _, _, target, _, _ := deliverySetup(t)
		ctx := context.Background()

		msgID := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     target.ProjectID,
			Sender:        "agent:" + target.Slug,
			SenderID:      target.ID,
			Recipient:     "user:bob@example.com",
			RecipientID:   target.ID,
			Msg:           "to human",
			Type:          messages.TypeInstruction,
			AgentID:       target.ID,
			DispatchState: store.MessageDispatchDispatched,
		}))

		rr, resp := postMessageReport(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailuresRequest{
			Deliveries: []messageDeliveryConfirmation{{MessageID: msgID, AgentID: target.ID, ProjectID: target.ProjectID}},
		})
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 0, resp.Delivered)
		assert.Equal(t, 1, resp.Ignored)

		row, err := s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDispatched, row.DispatchState)
	})

	t.Run("never_overwrites_failed_or_terminal_states", func(t *testing.T) {
		srv, s, _, sender, target, _, _ := deliverySetup(t)
		ctx := context.Background()

		result, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "already-failed"))
		require.Nil(t, dmErr)
		require.NoError(t, s.MarkMessageFailed(ctx, result.MessageID, "broker failed"))

		rr, resp := postMessageReport(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailuresRequest{
			Deliveries: []messageDeliveryConfirmation{{MessageID: result.MessageID}},
		})
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 0, resp.Delivered)
		assert.Equal(t, 1, resp.Ignored)

		row, err := s.GetMessage(ctx, result.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchFailed, row.DispatchState)
	})

	t.Run("rejects_oversized_deliveries_report", func(t *testing.T) {
		srv, _, _, _, target, _, _ := deliverySetup(t)
		deliveries := make([]messageDeliveryConfirmation, maxMessageFailuresPerReport+1)
		for i := range deliveries {
			deliveries[i] = messageDeliveryConfirmation{MessageID: api.NewUUID()}
		}
		rr, _ := postMessageReport(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailuresRequest{
			Deliveries: deliveries,
		})
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("old_broker_payload_without_deliveries_field_still_works", func(t *testing.T) {
		srv, _, _, sender, target, _, _ := deliverySetup(t)
		ctx := context.Background()

		result, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "old-broker"))
		require.Nil(t, dmErr)

		// Exact legacy JSON shape (no deliveries key).
		legacyBody := fmt.Sprintf(`{"failures":[{"messageId":%q,"reason":"legacy failure"}]}`, result.MessageID)
		httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+target.RuntimeBrokerID+"/message-failures", strings.NewReader(legacyBody))
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq = httpReq.WithContext(contextWithBrokerIdentity(httpReq.Context(), NewBrokerIdentity(target.RuntimeBrokerID)))
		rr := httptest.NewRecorder()
		srv.handleRuntimeBrokerByIDInternal(rr, httpReq, target.RuntimeBrokerID, "message-failures")
		require.Equal(t, http.StatusOK, rr.Code)

		var resp messageDeliveryFailuresResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.Marked)
		assert.Equal(t, 0, resp.Delivered)
	})

	t.Run("cas_loss_to_concurrent_failure_or_delivery_ignored_without_sse", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			raceWrite func(ctx context.Context, inner store.Store, msgID string) error
			wantState string
		}{
			{
				name: "already_failed_before_cas",
				raceWrite: func(ctx context.Context, inner store.Store, msgID string) error {
					return inner.MarkMessageFailed(ctx, msgID, "concurrent failure")
				},
				wantState: store.MessageDispatchFailed,
			},
			{
				name: "already_delivered_before_cas",
				raceWrite: func(ctx context.Context, inner store.Store, msgID string) error {
					won, err := inner.MarkMessageDelivered(ctx, msgID, "")
					if err != nil {
						return err
					}
					if !won {
						return fmt.Errorf("expected concurrent MarkMessageDelivered to win")
					}
					return nil
				},
				wantState: store.MessageDispatchDelivered,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, s, wrapped, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *casLossDeliveryStore {
					return &casLossDeliveryStore{
						Store: inner,
						fault: f,
						onBefore: func(ctx context.Context, msgID string) error {
							return tc.raceWrite(ctx, inner, msgID)
						},
					}
				})
				ctx := context.Background()

				projectID := setupBrokerTestProject(t, s)
				target := setupBrokerTestAgent(t, s, projectID, "cas-loss-target", "running")

				ev := NewChannelEventPublisher()
				defer ev.Close()
				srv.SetEventPublisher(ev)
				ch, unsub := ev.Subscribe("agent." + target.ID + ".message")
				defer unsub()

				msgID := api.NewUUID()
				require.NoError(t, s.CreateMessage(ctx, &store.Message{
					ID:            msgID,
					ProjectID:     projectID,
					Sender:        "user:alice@example.com",
					SenderID:      tid("user-alice-cas"),
					Recipient:     "agent:" + target.Slug,
					RecipientID:   target.ID,
					Msg:           "hello cas race",
					Type:          messages.TypeInstruction,
					AgentID:       target.ID,
					CreatedAt:     time.Now(),
					DispatchState: store.MessageDispatchDispatched,
				}))

				fault.Arm()
				rr, resp := postMessageReport(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailuresRequest{
					Deliveries: []messageDeliveryConfirmation{{MessageID: msgID, AgentID: target.ID, ProjectID: target.ProjectID}},
				})
				require.Equal(t, http.StatusOK, rr.Code)
				assert.Equal(t, int32(1), wrapped.calls.Load(),
					"must reach MarkMessageDelivered CAS (not stop at pre-CAS switch)")
				assert.Equal(t, 0, resp.Delivered)
				assert.Equal(t, 1, resp.Ignored)

				row, err := s.GetMessage(ctx, msgID)
				require.NoError(t, err)
				assert.Equal(t, tc.wantState, row.DispatchState)

				select {
				case evt := <-ch:
					t.Fatalf("unexpected live SSE event published on CAS loss: %s", string(evt.Data))
				default:
				}
			})
		}
	})

	t.Run("publishes_SSE_with_live_finalization_context_when_request_cancelled_during_cas", func(t *testing.T) {
		var reqCancel context.CancelFunc
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *casLossDeliveryStore {
			return &casLossDeliveryStore{
				Store: inner,
				fault: f,
				onBefore: func(_ context.Context, _ string) error {
					if reqCancel != nil {
						reqCancel()
					}
					return nil
				},
			}
		})
		ctx := context.Background()

		projectID := setupBrokerTestProject(t, s)
		target := setupBrokerTestAgent(t, s, projectID, "fin-ctx-target", "running")

		pub := &ctxCheckEventPublisher{}
		srv.SetEventPublisher(pub)

		msgID := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     projectID,
			Sender:        "user:alice@example.com",
			SenderID:      tid("user-alice-finctx"),
			Recipient:     "agent:" + target.Slug,
			RecipientID:   target.ID,
			Msg:           "hello finCtx",
			Type:          messages.TypeInstruction,
			AgentID:       target.ID,
			CreatedAt:     time.Now(),
			DispatchState: store.MessageDispatchDispatched,
		}))

		reqCtx, cancel := context.WithCancel(ctx)
		reqCancel = cancel
		defer cancel()

		fault.Arm()
		ok := srv.applyBrokerMessageDeliveryOutcome(reqCtx, target.RuntimeBrokerID, messageDeliveryConfirmation{
			MessageID: msgID,
			AgentID:   target.ID,
			ProjectID: target.ProjectID,
		})
		assert.True(t, ok)
		assert.ErrorIs(t, reqCtx.Err(), context.Canceled, "request context should have been cancelled during CAS")
		assert.True(t, pub.called, "expected live SSE event to be published")
		assert.NoError(t, pub.ctxErr, "PublishUserMessage must receive a live finalization context, not the cancelled request context")
	})

	t.Run("unconfirmed_publishes_live_SSE_partial_update_for_user_sender", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		projectID := setupBrokerTestProject(t, s)
		target := setupBrokerTestAgent(t, s, projectID, "partial-live-target", "running")

		pub := &ctxCheckEventPublisher{}
		srv.SetEventPublisher(pub)

		msgID := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     projectID,
			Sender:        "user:alice@example.com",
			SenderID:      tid("user-alice-partial"),
			Recipient:     "agent:" + target.Slug,
			RecipientID:   target.ID,
			Msg:           "hello partial",
			Type:          messages.TypeInstruction,
			AgentID:       target.ID,
			CreatedAt:     time.Now(),
			DispatchState: store.MessageDispatchDispatched,
		}))

		ok := srv.applyBrokerMessageDeliveryOutcome(ctx, target.RuntimeBrokerID, messageDeliveryConfirmation{
			MessageID: msgID,
			AgentID:   target.ID,
			ProjectID: target.ProjectID,
			Outcome:   "unconfirmed",
			Stage:     "confirm",
			Attempts:  2,
		})
		assert.True(t, ok)
		assert.True(t, pub.called, "expected live SSE event to be published for partial/unconfirmed delivery")
		assert.Equal(t, 1, pub.count, "expected exactly one live SSE publish")
		assert.NoError(t, pub.ctxErr)
		require.NotNil(t, pub.msg)
		assert.Equal(t, msgID, pub.msg.ID)
		assert.Equal(t, store.MessageDispatchPartial, pub.msg.DispatchState)
		assert.Equal(t, store.DeliveryStatusUnconfirmed, pub.msg.DeliveryStatus)

		// A duplicate unconfirmed report after the row is already partial must not republish.
		okDup := srv.applyBrokerMessageDeliveryOutcome(ctx, target.RuntimeBrokerID, messageDeliveryConfirmation{
			MessageID: msgID,
			AgentID:   target.ID,
			ProjectID: target.ProjectID,
			Outcome:   "unconfirmed",
			Stage:     "confirm",
			Attempts:  2,
		})
		assert.False(t, okDup)
		assert.Equal(t, 1, pub.count, "duplicate unconfirmed report must not publish a second SSE event")
	})

	t.Run("unconfirmed_cas_loss_publishes_no_sse", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			raceFn    func(ctx context.Context, s store.Store, id string) error
			wantState string
		}{
			{
				name: "already_failed_before_cas",
				raceFn: func(ctx context.Context, s store.Store, id string) error {
					_, err := s.FailUndeliveredMessage(ctx, id, "concurrent failure")
					return err
				},
				wantState: store.MessageDispatchFailed,
			},
			{
				name: "already_delivered_before_cas",
				raceFn: func(ctx context.Context, s store.Store, id string) error {
					_, err := s.MarkMessageDelivered(ctx, id, "")
					return err
				},
				wantState: store.MessageDispatchDelivered,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var wrapped *casLossDeliveryStore
				srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *casLossDeliveryStore {
					wrapped = &casLossDeliveryStore{
						Store: inner,
						fault: f,
						onBefore: func(ctx context.Context, msgID string) error {
							return tc.raceFn(ctx, inner, msgID)
						},
					}
					return wrapped
				})
				ctx := context.Background()

				projectID := setupBrokerTestProject(t, s)
				target := setupBrokerTestAgent(t, s, projectID, "partial-cas-target", "running")

				pub := NewChannelEventPublisher()
				defer pub.Close()
				srv.SetEventPublisher(pub)
				ch, unsub := pub.Subscribe("agent." + target.ID + ".message")
				defer unsub()

				msgID := api.NewUUID()
				require.NoError(t, s.CreateMessage(ctx, &store.Message{
					ID:            msgID,
					ProjectID:     projectID,
					Sender:        "user:alice@example.com",
					SenderID:      tid("user-alice-partial-cas"),
					Recipient:     "agent:" + target.Slug,
					RecipientID:   target.ID,
					Msg:           "hello partial cas",
					Type:          messages.TypeInstruction,
					AgentID:       target.ID,
					CreatedAt:     time.Now(),
					DispatchState: store.MessageDispatchDispatched,
				}))

				fault.Arm()
				rr, resp := postMessageReport(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailuresRequest{
					Deliveries: []messageDeliveryConfirmation{{
						MessageID: msgID,
						AgentID:   target.ID,
						ProjectID: target.ProjectID,
						Outcome:   "unconfirmed",
						Stage:     "confirm",
						Attempts:  2,
					}},
				})
				require.Equal(t, http.StatusOK, rr.Code)
				assert.Equal(t, int32(1), wrapped.calls.Load(),
					"must reach MarkMessageUnconfirmed CAS")
				assert.Equal(t, 0, resp.Delivered)
				assert.Equal(t, 1, resp.Ignored)

				row, err := s.GetMessage(ctx, msgID)
				require.NoError(t, err)
				assert.Equal(t, tc.wantState, row.DispatchState)

				select {
				case evt := <-ch:
					t.Fatalf("unexpected live SSE event published on partial CAS loss: %s", string(evt.Data))
				default:
				}
			})
		}
	})
}

type ctxCheckEventPublisher struct {
	noopEventPublisher
	called bool
	count  int
	ctxErr error
	msg    *store.Message
}

func (p *ctxCheckEventPublisher) PublishUserMessage(ctx context.Context, msg *store.Message, _ []AttachmentRef, _ []artifacts.MessageRef, _ ...ChatEventOption) {
	p.called = true
	p.count++
	p.ctxErr = ctx.Err()
	if msg != nil {
		cp := *msg
		p.msg = &cp
	}
}

type casLossDeliveryStore struct {
	store.Store
	fault    *storeFaultSwitch
	onBefore func(ctx context.Context, msgID string) error
	calls    atomic.Int32
}

func (w *casLossDeliveryStore) MarkMessageDelivered(ctx context.Context, id string, outcome string) (bool, error) {
	if !w.fault.Active() {
		return w.Store.MarkMessageDelivered(ctx, id, outcome)
	}
	w.calls.Add(1)
	if w.onBefore != nil {
		if err := w.onBefore(ctx, id); err != nil {
			return false, err
		}
	}
	return w.Store.MarkMessageDelivered(ctx, id, outcome)
}

func (w *casLossDeliveryStore) MarkMessageUnconfirmed(ctx context.Context, id string, outcome string) (bool, error) {
	if !w.fault.Active() {
		return w.Store.MarkMessageUnconfirmed(ctx, id, outcome)
	}
	w.calls.Add(1)
	if w.onBefore != nil {
		if err := w.onBefore(ctx, id); err != nil {
			return false, err
		}
	}
	return w.Store.MarkMessageUnconfirmed(ctx, id, outcome)
}

// TestBufferedFlushFailure_ContainerNotRunning_HoldsAndAutoWakes verifies
// Gap 1 Option A (ptone/scion#9593): when a broker reports a provably pre-paste
// async buffer flush failure (code=awaiting_session, reason=container_not_running),
// the hub holds the row instead of failing it:
//   - suspended(stalled) with idle_suspend enabled -> hold_kind=suspended + auto-wake
//   - already restarted on a new RunID -> hold_kind=ready + rebind + immediate redrive
//   - suspended(user) -> hold_kind=suspended (no auto-wake)
//   - stopped -> falls through to FailUndeliveredMessage ("agent container is not running")
func TestBufferedFlushFailure_ContainerNotRunning_HoldsAndAutoWakes(t *testing.T) {
	t.Run("suspended_stalled_holds_and_triggers_auto_wake", func(t *testing.T) {
		srv, s, _, sender, target, _, disp := deliverySetup(t)
		setIdleSuspendExperiment(t, srv, true)
		ctx := context.Background()

		_, err := s.SetAgentRunID(ctx, target.ID, "run-before-suspend", nil)
		require.NoError(t, err)
		target, err = s.GetAgent(ctx, target.ID)
		require.NoError(t, err)

		res, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "buffered before stalled suspend"))
		require.Nil(t, dmErr)
		require.Len(t, disp.getCalls(), 1)

		// Target auto-suspends (stalled) before the broker's debounce buffer flushes.
		require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonStalled),
		}))

		// Install a wake-capable dispatcher so auto-wake can resume target.
		wakeDisp := newStalledRaceDispatcher()
		srv.SetDispatcher(wakeDisp)

		rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
			MessageID: res.MessageID,
			AgentID:   target.Slug,
			ProjectID: target.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonContainerNotRunning,
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 1, resp.Held)
		assert.Equal(t, 0, resp.Marked)

		// Auto-wake must resume target; once DispatchAgentStart has run, mark
		// the woken agent running + waiting_for_input (simulating the resumed
		// container's readiness report) so waitForAgentReady and redrive finish.
		require.Eventually(t, func() bool {
			return len(wakeDisp.getStartCalls()) == 1
		}, 5*time.Second, 20*time.Millisecond, "container_not_running on suspended(stalled) must trigger background auto-wake")

		require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityWaitingForInput),
		}))

		require.Eventually(t, func() bool {
			return wakeDisp.msgCalls.Load() >= 1
		}, 5*time.Second, 20*time.Millisecond, "held message must be redriven after auto-wake and readiness")
	})

	t.Run("already_restarted_rebinds_launch_and_redrives_immediately", func(t *testing.T) {
		srv, s, _, sender, target, _, disp := deliverySetup(t)
		ctx := context.Background()

		_, err := s.SetAgentRunID(ctx, target.ID, "run-old", nil)
		require.NoError(t, err)
		target, err = s.GetAgent(ctx, target.ID)
		require.NoError(t, err)

		res, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "buffered before quick restart"))
		require.Nil(t, dmErr)
		require.Len(t, disp.getCalls(), 1)

		// Target auto-suspended and restarted under a new RunID before /message-failures arrived.
		_, err = s.SetAgentRunID(ctx, target.ID, "run-new", nil)
		require.NoError(t, err)
		require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityWaitingForInput),
		}))

		rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
			MessageID: res.MessageID,
			AgentID:   target.Slug,
			ProjectID: target.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonContainerNotRunning,
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 1, resp.Held)
		assert.Equal(t, 0, resp.Marked)

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) >= 2
		}, 5*time.Second, 20*time.Millisecond, "already-restarted target must rebind hold_launch_id and redrive immediately")
	})

	t.Run("suspended_user_holds_without_auto_wake", func(t *testing.T) {
		srv, s, _, sender, target, _, _ := deliverySetup(t)
		setIdleSuspendExperiment(t, srv, true)
		ctx := context.Background()

		_, err := s.SetAgentRunID(ctx, target.ID, "run-user-susp", nil)
		require.NoError(t, err)
		target, err = s.GetAgent(ctx, target.ID)
		require.NoError(t, err)

		res, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "buffered before user suspend"))
		require.Nil(t, dmErr)

		require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonUser),
		}))
		wakeDisp := newStalledRaceDispatcher()
		srv.SetDispatcher(wakeDisp)

		rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
			MessageID: res.MessageID,
			AgentID:   target.Slug,
			ProjectID: target.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonContainerNotRunning,
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 1, resp.Held)
		assert.Equal(t, 0, resp.Marked)

		row, err := s.GetMessage(ctx, res.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, row.DispatchState)
		assert.Equal(t, store.MessageHoldKindSuspended, row.HoldKind)
		assert.Empty(t, wakeDisp.getStartCalls(), "user-suspended target must NOT auto-wake")
	})

	t.Run("stopped_target_falls_through_to_failed", func(t *testing.T) {
		srv, s, _, sender, target, _, _ := deliverySetup(t)
		ctx := context.Background()

		res, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "buffered before stop"))
		require.Nil(t, dmErr)

		require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseStopped),
		}))

		rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
			MessageID: res.MessageID,
			AgentID:   target.Slug,
			ProjectID: target.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonContainerNotRunning,
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 0, resp.Held)
		assert.Equal(t, 1, resp.Marked)

		row, err := s.GetMessage(ctx, res.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchFailed, row.DispatchState)
		require.NotNil(t, row.DispatchFailureReason)
		assert.Equal(t, "agent container is not running", *row.DispatchFailureReason)
	})
}

func TestHandleBrokerMessageFailures_NotReadyDiag(t *testing.T) {
	t.Run("hold_branch_stores_ready_reason_and_logs_sanitized_detail", func(t *testing.T) {
		srv, s, _, sender, target, _, _ := deliverySetup(t)
		ctx := context.Background()

		var logBuf bytes.Buffer
		origLog := srv.messageLog
		srv.messageLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		t.Cleanup(func() { srv.messageLog = origLog })

		res, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "exec not_ready hold"))
		require.Nil(t, dmErr)

		rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
			MessageID: res.MessageID,
			AgentID:   target.Slug,
			ProjectID: target.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonNotReady,
			ReadyDiag: &tmuxdeliver.ReadyDiag{
				Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
				Detail: "top\x1b[31m\u202e\n>\nbottom",
			},
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 1, resp.Held)
		assert.Equal(t, 0, resp.Marked)

		row, err := s.GetMessage(ctx, res.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, row.DispatchState)
		assert.Equal(t, store.MessageHoldKindReady, row.HoldKind)
		require.NotNil(t, row.DeliveryOutcome)
		assert.Equal(t, "not_ready", row.DeliveryOutcome.Outcome)
		assert.Equal(t, "ready", row.DeliveryOutcome.Stage)
		assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, row.DeliveryOutcome.ReadyReason)

		logText := logBuf.String()
		assert.Contains(t, logText, "ready_reason=pane_unmatched")
		assert.Contains(t, logText, `ready_detail="top[31m > bottom"`)
		assert.NotContains(t, logText, "\x1b")
	})

	t.Run("hold_branch_drops_invalid_ready_reason_without_detail", func(t *testing.T) {
		srv, s, _, sender, target, _, _ := deliverySetup(t)
		ctx := context.Background()

		res, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "exec invalid diag"))
		require.Nil(t, dmErr)

		rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
			MessageID: res.MessageID,
			AgentID:   target.Slug,
			ProjectID: target.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonNotReady,
			ReadyDiag: &tmuxdeliver.ReadyDiag{
				Reason: "INVALID CODE!",
			},
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 1, resp.Held)

		row, err := s.GetMessage(ctx, res.MessageID)
		require.NoError(t, err)
		require.NotNil(t, row.DeliveryOutcome)
		assert.Equal(t, "not_ready", row.DeliveryOutcome.Outcome)
		assert.Empty(t, row.DeliveryOutcome.ReadyReason)
	})

	t.Run("fail_through_formats_notice_with_reason_and_preserves_stored_base", func(t *testing.T) {
		srv, s, proj, sender, target, _, disp := deliverySetup(t)
		ctx := context.Background()

		b := eventbus.NewInProcessEventBus(slog.Default())
		defer func() { _ = b.Close() }()
		events := NewChannelEventPublisher()
		defer events.Close()
		srv.SetMessageBrokerProxy(NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return disp }, slog.Default()))

		// A row already in partial cannot be held by HoldMessageAwaitingSession,
		// so it falls through to FailUndeliveredMessage.
		msgID := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     proj.ID,
			Sender:        "agent:" + sender.Slug,
			SenderID:      sender.ID,
			Recipient:     "agent:" + target.Slug,
			RecipientID:   target.ID,
			Msg:           "exec fail-through with diag",
			Type:          "instruction",
			AgentID:       sender.ID,
			DispatchState: store.MessageDispatchPartial,
		}))

		rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
			MessageID: msgID,
			AgentID:   target.Slug,
			ProjectID: target.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonNotReady,
			ReadyDiag: &tmuxdeliver.ReadyDiag{
				Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
				Detail: "secret\x1b[31m pane text",
			},
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 0, resp.Held)
		assert.Equal(t, 1, resp.Marked)

		// Stored DispatchFailureReason stays the short base string (design §4.6).
		row, err := s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchFailed, row.DispatchState)
		require.NotNil(t, row.DispatchFailureReason)
		assert.Equal(t, "agent harness did not become ready", *row.DispatchFailureReason)

		// Sender notice is enriched with formatNotReadyReason and never leaks pane detail.
		var notice *dispatchCall
		for _, c := range disp.getCalls() {
			if c.Agent.ID == sender.ID {
				c := c
				notice = &c
			}
		}
		require.NotNil(t, notice, "sending agent must be notified of fail-through failure")
		assert.Equal(t, "DELIVERY_FAILED", notice.StructuredMessage.Status)
		assert.Contains(t, notice.Message, `Message delivery failed to agent "`+target.Slug+`":`)
		assert.Contains(t, notice.Message, "agent harness did not become ready — harness pane did not match ready prompt [pane_unmatched]")
		assert.Contains(t, notice.Message, "Inspect with `scion look "+target.Slug+"`.")
		assert.NotContains(t, notice.Message, "secret")
		assert.NotContains(t, notice.Message, "\x1b")
	})

	t.Run("fail_through_without_ready_diag_mixed_version", func(t *testing.T) {
		srv, s, proj, sender, target, _, disp := deliverySetup(t)
		ctx := context.Background()

		b := eventbus.NewInProcessEventBus(slog.Default())
		defer func() { _ = b.Close() }()
		events := NewChannelEventPublisher()
		defer events.Close()
		srv.SetMessageBrokerProxy(NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return disp }, slog.Default()))

		msgID := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     proj.ID,
			Sender:        "agent:" + sender.Slug,
			SenderID:      sender.ID,
			Recipient:     "agent:" + target.Slug,
			RecipientID:   target.ID,
			Msg:           "exec fail-through legacy broker",
			Type:          "instruction",
			AgentID:       sender.ID,
			DispatchState: store.MessageDispatchPartial,
		}))

		rr, resp := postMessageFailures(t, srv, target.RuntimeBrokerID, target.RuntimeBrokerID, messageDeliveryFailure{
			MessageID: msgID,
			AgentID:   target.Slug,
			ProjectID: target.ProjectID,
			Code:      messageFailureCodeAwaitingSession,
			Reason:    messageFailureReasonNotReady,
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, 0, resp.Held)
		assert.Equal(t, 1, resp.Marked)

		row, err := s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		require.NotNil(t, row.DispatchFailureReason)
		assert.Equal(t, "agent harness did not become ready", *row.DispatchFailureReason)

		var notice *dispatchCall
		for _, c := range disp.getCalls() {
			if c.Agent.ID == sender.ID {
				c := c
				notice = &c
			}
		}
		require.NotNil(t, notice)
		assert.Contains(t, notice.Message, "agent harness did not become ready. Inspect with `scion look "+target.Slug+"`.")
	})
}
