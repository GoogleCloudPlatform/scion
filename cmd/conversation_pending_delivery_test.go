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

package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConversationCatchUpAndMessages_PendingDeliveryAnnotation verifies
// ptone/scion#10323 (design §3.6, D7-A):
//   - `scion conversation catch-up` and `scion conversation messages` print
//     `(pending delivery to <recipient>)` on rows addressed to the caller whose
//     deliveryStatus is `accepted` (in both default table and `--full` modes);
//   - the annotation is absent on delivered rows and on rows addressed to other
//     recipients (even when accepted);
//   - `--json` output carries `deliveryStatus` on every row;
//   - neither command mutates state (read-only GET requests only).
func TestConversationCatchUpAndMessages_PendingDeliveryAnnotation(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()
	origMsgJSON := outputJSONFlag
	origCatchUpJSON := outputJSONFlag
	origCatchUpSince := convCatchUpSince
	defer func() {
		outputJSONFlag = origMsgJSON
		outputJSONFlag = origCatchUpJSON
		convCatchUpSince = origCatchUpSince
		if f := conversationMessagesCmd.Flags().Lookup("full"); f != nil {
			_ = f.Value.Set("false")
		}
		if f := conversationCatchUpCmd.Flags().Lookup("full"); f != nil {
			_ = f.Value.Set("false")
		}
	}()

	const (
		convID     = "77777777-7777-7777-7777-777777777777"
		callerID   = "agent-uuid-caller"
		callerSlug = "worker-a"
		otherID    = "agent-uuid-other"
	)
	base := time.Now().UTC().Add(-5 * time.Minute)
	recentDeliveredAt := time.Now().UTC().Add(-5 * time.Minute)
	staleDeliveredAt := time.Now().UTC().Add(-35 * time.Minute)
	verifiedFalse := false
	fixtures := []store.Message{
		{
			ID:             "msg-caller-pending",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_PENDING_BODY",
			DispatchState:  store.MessageDispatchPending,
			DeliveryStatus: store.DeliveryStatusAccepted,
			CreatedAt:      base.Add(4 * time.Minute),
		},
		{
			ID:             "msg-caller-accepted",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_ACCEPTED_BODY",
			DispatchState:  store.MessageDispatchDispatched,
			DeliveryStatus: store.DeliveryStatusAccepted,
			CreatedAt:      base.Add(3 * time.Minute),
		},
		{
			ID:             "msg-caller-held-derived",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_HELD_BODY",
			DispatchState:  store.MessageDispatchAwaitingSession,
			// DeliveryStatus intentionally empty to verify derivation fallback.
			CreatedAt: base.Add(2 * time.Minute),
		},
		{
			ID:             "msg-caller-deferred",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_DEFERRED_BODY",
			DispatchState:  store.MessageDispatchDeferred,
			// DeliveryStatus intentionally empty to verify derivation produces "deferred".
			CreatedAt: base.Add(90 * time.Second),
		},
		{
			ID:             "msg-caller-decision-confirm",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_DECISION_CONFIRM_BODY",
			Type:           messages.TypeDecisionResponse,
			DispatchState:  store.MessageDispatchDispatched,
			DeliveryStatus: store.DeliveryStatusAccepted,
			// DispatchedAt intentionally nil: legacy pre-10525 comment-free confirmation.
			CreatedAt: base.Add(75 * time.Second),
		},
		{
			ID:             "msg-caller-decision-confirm-na",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_DECISION_CONFIRM_NA_BODY",
			Type:           messages.TypeDecisionResponse,
			DispatchState:  store.MessageDispatchNotApplicable,
			// DeliveryStatus intentionally empty to verify derivation produces "not_applicable".
			CreatedAt: base.Add(70 * time.Second),
		},
		{
			ID:             "msg-caller-delivered",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_DELIVERED_BODY",
			DispatchState:  store.MessageDispatchDelivered,
			DeliveryStatus: store.DeliveryStatusDelivered,
			CreatedAt:      base.Add(1 * time.Minute),
		},
		{
			ID:             "msg-caller-busy-recent",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_BUSY_RECENT_BODY",
			DispatchState:  store.MessageDispatchDelivered,
			DeliveryStatus: store.DeliveryStatusDelivered,
			DeliveredAt:    &recentDeliveredAt,
			DeliveryOutcome: &store.DeliveryOutcome{
				Outcome:  "delivered",
				Verified: &verifiedFalse,
				Verify:   "busy",
				Attempts: 1,
			},
			CreatedAt: base.Add(50 * time.Second),
		},
		{
			ID:             "msg-caller-busy-stale",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:" + callerSlug,
			RecipientID:    callerID,
			Msg:            "CALLER_BUSY_STALE_BODY",
			DispatchState:  store.MessageDispatchDelivered,
			DeliveryStatus: store.DeliveryStatusDelivered,
			DeliveredAt:    &staleDeliveredAt,
			DeliveryOutcome: &store.DeliveryOutcome{
				Outcome:  "delivered",
				Verified: &verifiedFalse,
				Verify:   "busy",
				Attempts: 1,
			},
			CreatedAt: base.Add(40 * time.Second),
		},
		{
			ID:             "msg-other-busy-recent",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:worker-b",
			RecipientID:    otherID,
			Msg:            "OTHER_BUSY_RECENT_BODY",
			DispatchState:  store.MessageDispatchDelivered,
			DeliveryStatus: store.DeliveryStatusDelivered,
			DeliveredAt:    &recentDeliveredAt,
			DeliveryOutcome: &store.DeliveryOutcome{
				Outcome:  "delivered",
				Verified: &verifiedFalse,
				Verify:   "busy",
				Attempts: 1,
			},
			CreatedAt: base.Add(30 * time.Second),
		},
		{
			ID:             "msg-other-accepted",
			ConversationID: convID,
			Sender:         "user:alice@example.com",
			Recipient:      "agent:worker-b",
			RecipientID:    otherID,
			Msg:            "OTHER_ACCEPTED_BODY",
			DispatchState:  store.MessageDispatchDispatched,
			DeliveryStatus: store.DeliveryStatusAccepted,
			CreatedAt:      base,
		},
	}

	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.URL.Path == "/api/v1/conversations/"+convID+"/messages" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": fixtures})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "proj-10323")
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
	t.Setenv("SCION_AGENT_ID", callerID)
	t.Setenv("SCION_AGENT_SLUG", callerSlug)
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectPath = setupProjectWithoutHubEnabled(t, tmpHome)

	assertTableAnnotations := func(t *testing.T, out string) {
		t.Helper()
		const wantNote = "(pending delivery to agent:worker-a)"
		const wantBusyNote = "(delivered while busy to agent:worker-a; may still be queued in harness input)"
		assert.Equal(t, 3, strings.Count(out, wantNote),
			"expected annotation on exactly the 3 in-flight rows addressed to caller (pending, dispatched, awaiting_session); output:\n%s", out)
		assert.Equal(t, 1, strings.Count(out, wantBusyNote),
			"expected busy-delivery annotation on exactly the 1 recent verify:busy row addressed to caller; output:\n%s", out)
		assert.NotContains(t, out, "(pending delivery to agent:worker-b)",
			"other recipient's accepted row must not be annotated; output:\n%s", out)
		assert.NotContains(t, out, "(delivered while busy to agent:worker-b",
			"other recipient's busy row must not be annotated; output:\n%s", out)
		// Verify delivered, deferred, stale-busy, and other-recipient rows do not have an unexpected notice right after them.
		lines := strings.Split(out, "\n")
		for i, line := range lines {
			if strings.Contains(line, "CALLER_DEFERRED_BODY") && i+1 < len(lines) {
				assert.NotContains(t, lines[i+1], "pending delivery",
					"deferred row must never be followed by pending delivery notice")
			}
			if strings.Contains(line, "CALLER_DECISION_CONFIRM_BODY") && i+1 < len(lines) {
				assert.NotContains(t, lines[i+1], "pending delivery",
					"legacy comment-free decision confirmation must not be followed by pending delivery notice")
			}
			if strings.Contains(line, "CALLER_DECISION_CONFIRM_NA_BODY") && i+1 < len(lines) {
				assert.NotContains(t, lines[i+1], "pending delivery",
					"not_applicable decision confirmation must not be followed by pending delivery notice")
			}
			if strings.Contains(line, "CALLER_DELIVERED_BODY") && i+1 < len(lines) {
				assert.NotContains(t, lines[i+1], "pending delivery",
					"delivered row must not be followed by pending delivery notice")
				assert.NotContains(t, lines[i+1], "delivered while busy",
					"ordinary delivered row must not be followed by busy delivery notice")
			}
			if strings.Contains(line, "CALLER_BUSY_RECENT_BODY") && i+1 < len(lines) {
				assert.Contains(t, lines[i+1], wantBusyNote,
					"recent verify:busy row addressed to caller must be followed by busy delivery notice")
			}
			if strings.Contains(line, "CALLER_BUSY_STALE_BODY") && i+1 < len(lines) {
				assert.NotContains(t, lines[i+1], "delivered while busy",
					"stale (>30m) verify:busy row must not be followed by busy delivery notice")
			}
			if strings.Contains(line, "OTHER_BUSY_RECENT_BODY") && i+1 < len(lines) {
				assert.NotContains(t, lines[i+1], "delivered while busy",
					"other recipient's verify:busy row must not be followed by busy delivery notice")
			}
			if strings.Contains(line, "OTHER_ACCEPTED_BODY") && i+1 < len(lines) {
				assert.NotContains(t, lines[i+1], "pending delivery",
					"other recipient's row must not be followed by pending delivery notice")
			}
		}
	}

	assertFullAnnotations := func(t *testing.T, out string) {
		t.Helper()
		const wantNote = "(pending delivery to agent:worker-a)"
		const wantBusyNote = "(delivered while busy to agent:worker-a; may still be queued in harness input)"
		assert.Equal(t, 3, strings.Count(out, wantNote),
			"expected annotation on exactly the 3 in-flight rows addressed to caller in --full mode; output:\n%s", out)
		assert.Equal(t, 1, strings.Count(out, wantBusyNote),
			"expected busy-delivery annotation on exactly the 1 recent verify:busy row addressed to caller in --full mode; output:\n%s", out)
		assert.NotContains(t, out, "(pending delivery to agent:worker-b)")
		assert.NotContains(t, out, "(delivered while busy to agent:worker-b")
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "msg-caller-pending") || strings.Contains(line, "msg-caller-accepted") || strings.Contains(line, "msg-caller-held-derived") {
				assert.Contains(t, line, wantNote)
			}
			if strings.Contains(line, "msg-caller-busy-recent") {
				assert.Contains(t, line, wantBusyNote)
			}
			if strings.Contains(line, "msg-caller-deferred") || strings.Contains(line, "msg-caller-decision-confirm") || strings.Contains(line, "msg-caller-decision-confirm-na") || strings.Contains(line, "msg-caller-delivered") || strings.Contains(line, "msg-caller-busy-stale") || strings.Contains(line, "msg-other-busy-recent") || strings.Contains(line, "msg-other-accepted") {
				assert.NotContains(t, line, "pending delivery")
				assert.NotContains(t, line, "delivered while busy")
			}
		}
	}

	assertJSONDeliveryStatus := func(t *testing.T, out string) {
		t.Helper()
		var parsed messageListJSONOutput
		require.NoError(t, json.Unmarshal([]byte(out), &parsed))
		require.Len(t, parsed.Items, 11)
		byID := map[string]store.Message{}
		for _, item := range parsed.Items {
			byID[item.ID] = item
		}
		assert.Equal(t, store.DeliveryStatusAccepted, byID["msg-caller-pending"].DeliveryStatus)
		assert.Equal(t, store.DeliveryStatusAccepted, byID["msg-caller-accepted"].DeliveryStatus)
		assert.Equal(t, store.DeliveryStatusAccepted, byID["msg-caller-held-derived"].DeliveryStatus)
		assert.Equal(t, store.DeliveryStatusDeferred, byID["msg-caller-deferred"].DeliveryStatus)
		assert.Equal(t, store.MessageDispatchDeferred, byID["msg-caller-deferred"].DispatchState)
		assert.Equal(t, store.DeliveryStatusAccepted, byID["msg-caller-decision-confirm"].DeliveryStatus)
		assert.Equal(t, store.DeliveryStatusNotApplicable, byID["msg-caller-decision-confirm-na"].DeliveryStatus)
		assert.Equal(t, store.MessageDispatchNotApplicable, byID["msg-caller-decision-confirm-na"].DispatchState)
		assert.Equal(t, store.DeliveryStatusDelivered, byID["msg-caller-delivered"].DeliveryStatus)
		assert.Equal(t, store.DeliveryStatusAccepted, byID["msg-other-accepted"].DeliveryStatus)
	}

	for _, tc := range []struct {
		name string
		run  func(full, asJSON bool) string
	}{
		{
			name: "catch-up",
			run: func(full, asJSON bool) string {
				convCatchUpSince = "2h"
				outputJSONFlag = asJSON
				if asJSON {
					outputFormat = "json"
				} else {
					outputFormat = ""
				}
				convCatchUpFull = full
				cmd := &cobra.Command{}
				cmd.SetContext(context.Background())
				return captureStdout(t, func() {
					require.NoError(t, runConversationCatchUp(cmd, []string{convID}))
				})
			},
		},
		{
			name: "messages",
			run: func(full, asJSON bool) string {
				outputJSONFlag = asJSON
				if asJSON {
					outputFormat = "json"
				} else {
					outputFormat = ""
				}
				convMsgFull = full
				cmd := &cobra.Command{}
				cmd.SetContext(context.Background())
				return captureStdout(t, func() {
					require.NoError(t, runConversationMessages(cmd, []string{convID}))
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertTableAnnotations(t, tc.run(false, false))
			assertFullAnnotations(t, tc.run(true, false))
			assertJSONDeliveryStatus(t, tc.run(false, true))
		})
	}

	// D7-B was rejected: catch-up and messages must never mutate Hub state.
	for _, m := range methods {
		assert.Equal(t, http.MethodGet, m, "catch-up/messages must issue only GET requests")
	}
}

func TestConversationCaller_MatchesRecipient(t *testing.T) {
	caller := conversationCaller{agentID: "id-1", agentSlug: "worker-a", agentName: "Worker A"}

	assert.True(t, caller.matchesRecipient(&store.Message{RecipientID: "id-1", Recipient: "agent:worker-a"}))
	assert.False(t, caller.matchesRecipient(&store.Message{RecipientID: "id-2", Recipient: "agent:worker-a"}),
		"authoritative RecipientID mismatch must not match even if slug matches")
	assert.True(t, caller.matchesRecipient(&store.Message{Recipient: "agent:worker-a"}),
		"empty RecipientID falls back to agent:<slug>")
	assert.False(t, (conversationCaller{}).matchesRecipient(&store.Message{RecipientID: "id-1", Recipient: "agent:worker-a"}),
		"non-agent caller matches nothing")
}

func TestBusyQueuedDeliveryNotice_Boundary(t *testing.T) {
	caller := conversationCaller{agentID: "id-1", agentSlug: "worker-a"}
	now := time.Date(2026, 12, 10, 22, 0, 0, 0, time.UTC)
	atBoundary := now.Add(-busyDeliveryNoticeWindow)
	pastBoundary := now.Add(-busyDeliveryNoticeWindow - time.Second)
	verifiedFalse := false

	mk := func(deliveredAt *time.Time, verify string) *store.Message {
		return &store.Message{
			RecipientID:   "id-1",
			Recipient:     "agent:worker-a",
			DispatchState: store.MessageDispatchDelivered,
			DeliveredAt:   deliveredAt,
			DeliveryOutcome: &store.DeliveryOutcome{
				Outcome:  "delivered",
				Verified: &verifiedFalse,
				Verify:   verify,
			},
		}
	}

	assert.Equal(t, "(delivered while busy to agent:worker-a; may still be queued in harness input)",
		busyQueuedDeliveryNotice(mk(&atBoundary, "busy"), caller, now))
	assert.Empty(t, busyQueuedDeliveryNotice(mk(&pastBoundary, "busy"), caller, now))
	assert.Empty(t, busyQueuedDeliveryNotice(mk(nil, "busy"), caller, now))
	assert.Empty(t, busyQueuedDeliveryNotice(mk(&atBoundary, "hook:model-start"), caller, now))
}
