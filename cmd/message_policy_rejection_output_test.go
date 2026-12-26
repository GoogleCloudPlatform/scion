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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newPolicyRejectionTestHub(t *testing.T, handler http.HandlerFunc) *HubContext {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	return &HubContext{
		Client:    client,
		Endpoint:  srv.URL,
		ProjectID: "proj-test-12928",
	}
}

func writePolicyRejected422(w http.ResponseWriter, reason, policy, remediation string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	details := map[string]any{
		"class": "violation",
	}
	if policy != "" {
		details["policy"] = policy
	}
	if remediation != "" {
		details["remediation"] = remediation
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    apiclient.ErrCodeMessagePolicyRejected,
			"message": reason,
			"details": details,
		},
	})
}

func TestMessagePolicyRejection_TextStdoutAndTailSurvival(t *testing.T) {
	const (
		convID      = "conv:11111111-2222-3333-4444-555555555555"
		policyName  = "use-decisions-for-choices"
		reason      = "Plain-text choice menu rejected."
		remediation = "Resend with --decisions-file."
	)

	t.Run("conversation_outbound", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			writePolicyRejected422(w, reason, policyName, remediation)
		})
		ref, err := messaging.ParseReference(convID)
		require.NoError(t, err)

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendMessageViaConversation(hubCtx, ref, "Pick A or B", false, false, nil)
		})

		require.Error(t, sendErr)
		assert.Equal(t, 1, exitCodeFor(sendErr))
		assert.False(t, isReportedInJSON(sendErr), "stderr error banner must remain in text mode")

		var apiErr *apiclient.APIError
		require.True(t, errors.As(sendErr, &apiErr))
		assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode)
		assert.Equal(t, apiclient.ErrCodeMessagePolicyRejected, apiErr.Code)
		assert.Contains(t, sendErr.Error(), "message_policy_rejected")
		assert.Contains(t, sendErr.Error(), "(status: 422)")
		assert.Contains(t, sendErr.Error(), "policy: "+policyName)
		assert.Contains(t, sendErr.Error(), "remediation: "+remediation)

		wantLine := "NOT SENT (policy " + policyName + "): " + reason
		assert.Contains(t, stdout, wantLine)
		assert.Equal(t, wantLine, lastLine(stdout), "NOT SENT line must be the last stdout line so it survives | tail -1")
	})

	t.Run("user_outbound", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			writePolicyRejected422(w, reason, policyName, remediation)
		})

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendOutboundMessageViaHub(hubCtx, "user:alex@example.com", "Pick A or B", false)
		})

		require.Error(t, sendErr)
		assert.Equal(t, 1, exitCodeFor(sendErr))
		assert.Equal(t, "NOT SENT (policy "+policyName+"): "+reason, lastLine(stdout))
	})

	t.Run("agent_dm_via_convref", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			writePolicyRejected422(w, reason, policyName, remediation)
		})
		ref, err := messaging.ParseReference("@worker-agent")
		require.NoError(t, err)

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendMessageViaConversation(hubCtx, ref, "Pick A or B", false, false, nil)
		})

		require.Error(t, sendErr)
		assert.Equal(t, 1, exitCodeFor(sendErr))
		assert.Equal(t, "NOT SENT (policy "+policyName+"): "+reason, lastLine(stdout))
	})

	t.Run("agent_dm_direct", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			writePolicyRejected422(w, reason, policyName, remediation)
		})

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendMessageViaHub(hubCtx, "worker-agent", "Pick A or B", false, false)
		})

		require.Error(t, sendErr)
		assert.Equal(t, 1, exitCodeFor(sendErr))
		assert.Equal(t, "NOT SENT (policy "+policyName+"): "+reason, lastLine(stdout))
	})

	t.Run("multiline_reason_flattened_to_single_line", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			writePolicyRejected422(w, "Line one\nLine two", policyName, remediation)
		})

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendOutboundMessageViaHub(hubCtx, "user:alex@example.com", "Pick A or B", false)
		})

		require.Error(t, sendErr)
		assert.Equal(t, "NOT SENT (policy "+policyName+"): Line one Line two", lastLine(stdout))
	})

	t.Run("missing_policy_name_fallback", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			writePolicyRejected422(w, reason, "", "")
		})

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendOutboundMessageViaHub(hubCtx, "user:alex@example.com", "Pick A or B", false)
		})

		require.Error(t, sendErr)
		assert.Equal(t, "NOT SENT (message policy): "+reason, lastLine(stdout))
	})
}

func TestMessagePolicyRejection_JSONOutput(t *testing.T) {
	const (
		convID      = "conv:11111111-2222-3333-4444-555555555555"
		policyName  = "use-decisions-for-choices"
		reason      = "Plain-text choice menu rejected."
		remediation = "Resend with --decisions-file."
	)

	msgID3881State(t, "sender-agent")
	outputFormat = "json"
	hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		writePolicyRejected422(w, reason, policyName, remediation)
	})
	ref, err := messaging.ParseReference(convID)
	require.NoError(t, err)

	var sendErr error
	stdout := captureStdout(t, func() {
		sendErr = sendMessageViaConversation(hubCtx, ref, "Pick A or B", false, false, nil)
	})

	require.Error(t, sendErr)
	assert.Equal(t, 1, exitCodeFor(sendErr))
	assert.False(t, isReportedInJSON(sendErr), "stderr rejection error remains available for scripts")
	assert.Contains(t, sendErr.Error(), "message_policy_rejected")
	assert.Contains(t, sendErr.Error(), "(status: 422)")

	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &raw), "stdout must be valid JSON; got: %q", stdout)
	assert.Equal(t, "rejected", raw["status"])
	delivered, hasDelivered := raw["delivered"]
	require.True(t, hasDelivered, "delivered field must be present")
	assert.Equal(t, false, delivered)
	assert.Equal(t, apiclient.ErrCodeMessagePolicyRejected, raw["code"])
	assert.Equal(t, policyName, raw["policy"])
	assert.Equal(t, reason, raw["reason"])
	assert.Equal(t, remediation, raw["remediation"])
}

func TestMessagePolicyRejection_SuccessAndOtherErrorsUnchanged(t *testing.T) {
	const convID = "conv:11111111-2222-3333-4444-555555555555"

	t.Run("success_text_unchanged", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.OutboundMessageResult{
				MessageID:      "msg-ok-1",
				Status:         "sent",
				Recipient:      convID,
				RecipientID:    "recip-1",
				ConversationID: "11111111-2222-3333-4444-555555555555",
			})
		})
		ref, err := messaging.ParseReference(convID)
		require.NoError(t, err)

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendMessageViaConversation(hubCtx, ref, "Hello", false, false, nil)
		})

		require.NoError(t, sendErr)
		assert.NotContains(t, stdout, "NOT SENT")
		assert.Equal(t, "Message sent to "+convID+" (conversation 11111111-2222-3333-4444-555555555555, message msg-ok-1).", lastLine(stdout))
	})

	t.Run("success_json_unchanged", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		outputFormat = "json"
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.OutboundMessageResult{
				MessageID:      "msg-ok-2",
				Status:         "sent",
				Recipient:      convID,
				RecipientID:    "recip-1",
				ConversationID: "11111111-2222-3333-4444-555555555555",
			})
		})
		ref, err := messaging.ParseReference(convID)
		require.NoError(t, err)

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendMessageViaConversation(hubCtx, ref, "Hello", false, false, nil)
		})

		require.NoError(t, sendErr)
		var raw map[string]any
		require.NoError(t, json.Unmarshal([]byte(stdout), &raw))
		assert.Equal(t, "sent", raw["status"])
		assert.Equal(t, "msg-ok-2", raw["message_id"])
		_, hasDelivered := raw["delivered"]
		assert.False(t, hasDelivered)
	})

	t.Run("non_policy_error_does_not_print_not_sent", func(t *testing.T) {
		msgID3881State(t, "sender-agent")
		hubCtx := newPolicyRejectionTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    apiclient.ErrCodeForbidden,
					"message": "forbidden",
				},
			})
		})
		ref, err := messaging.ParseReference(convID)
		require.NoError(t, err)

		var sendErr error
		stdout := captureStdout(t, func() {
			sendErr = sendMessageViaConversation(hubCtx, ref, "Hello", false, false, nil)
		})

		require.Error(t, sendErr)
		assert.False(t, strings.Contains(stdout, "NOT SENT"))
	})
}
