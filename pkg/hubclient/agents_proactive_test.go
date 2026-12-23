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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProactiveEligibilityAndOutboundUpdateJSON(t *testing.T) {
	userID := uuid.NewString()
	prevRev := int64(1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/agents/agent-1/proactive-eligibility":
			var req ProactiveEligibilityRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.Equal(t, "voice-delegate:"+userID, req.Recipient)
			require.Equal(t, "blocker", req.Category)
			_ = json.NewEncoder(w).Encode(ProactiveEligibilityResponse{Eligible: true})
		case "/api/v1/agents/agent-1/outbound-message":
			var req OutboundMessageRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.Equal(t, "voice-delegate:"+userID, req.Recipient)
			require.NotNil(t, req.Update)
			require.Equal(t, "blocker", req.Update.Kind)
			require.Equal(t, int64(1), *req.Update.PreviousRevision)
			_ = json.NewEncoder(w).Encode(OutboundMessageResult{
				MessageID:   "msg-1",
				Status:      "sent",
				Recipient:   "user:alice@example.com",
				RecipientID: userID,
				UpdateOutcome: &ProactiveUpdateOutcome{
					Status:        "recorded",
					UpdateID:      "upd-1",
					TopicRevision: 2,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := New(srv.URL)
	require.NoError(t, err)

	elig, err := client.Agents().CheckProactiveEligibility(context.Background(), "agent-1", &ProactiveEligibilityRequest{
		Recipient: "voice-delegate:" + userID,
		Category:  "blocker",
	})
	require.NoError(t, err)
	require.True(t, elig.Eligible)

	res, err := client.Agents().SendOutboundMessage(context.Background(), "agent-1", &OutboundMessageRequest{
		Recipient: "voice-delegate:" + userID,
		Msg:       "Release blocked on test.",
		Update: &ProactiveUpdateInput{
			Kind:             "blocker",
			Topic:            "release",
			State:            "open",
			PreviousRevision: &prevRev,
			Summary:          "Release blocked on test.",
		},
	})
	require.NoError(t, err)
	require.NotNil(t, res.UpdateOutcome)
	require.Equal(t, "recorded", res.UpdateOutcome.Status)
	require.Equal(t, "upd-1", res.UpdateOutcome.UpdateID)
	require.Equal(t, int64(2), res.UpdateOutcome.TopicRevision)
}
