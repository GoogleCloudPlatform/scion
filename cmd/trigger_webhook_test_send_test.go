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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestTriggerWebhookTestSendCLI(t *testing.T) {
	const projID = "00000000-0000-4000-8000-000000000010"
	const epID = "00000000-0000-4000-8000-000000000020"

	resetFlags := func() {
		triggerWebhookTestSendSample = ""
		triggerWebhookTestSendPayloadFile = ""
		triggerWebhookTestSendType = ""
		triggerWebhookTestSendSubject = ""
		triggerWebhookTestSendYes = false
		outputFormat = ""
	}
	t.Cleanup(resetFlags)

	var (
		gotReq       hubclient.TestSendWebhookEndpointRequest
		testSendHits int
		simHits      int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/"+projID+"/webhook-endpoints/"+epID+"/test-send":
			testSendHits++
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(hubclient.TestSendWebhookEndpointResponse{
				EventID: "ev-test-9790",
				Status:  "queued",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/"+projID+"/triggers/simulate":
			simHits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"trigger":{"id":"tr-1","name":"deploy-rule"},"outcome":"matched","actions":[{"index":0,"type":"message","note":"would message agent ops"}]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origCtxFn := triggerHubContextFn
	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return &HubContext{Client: client, Endpoint: srv.URL}, projID, ctx, cancel, nil
	}
	t.Cleanup(func() { triggerHubContextFn = origCtxFn })

	origIsTTY := triggerWebhookTestSendIsTTY
	origStdin := triggerWebhookTestSendStdin
	t.Cleanup(func() {
		triggerWebhookTestSendIsTTY = origIsTTY
		triggerWebhookTestSendStdin = origStdin
	})

	t.Run("non_tty_without_yes_refused", func(t *testing.T) {
		resetFlags()
		triggerWebhookTestSendIsTTY = func() bool { return false }
		err := runTriggerWebhookTestSend(triggerWebhookTestSendCmd, []string{epID})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--yes is required")
		assert.Equal(t, 0, testSendHits)
	})

	t.Run("with_yes_and_payload_file_sends_confirm_true", func(t *testing.T) {
		resetFlags()
		triggerWebhookTestSendIsTTY = func() bool { return false }
		pf := filepath.Join(t.TempDir(), "payload.json")
		require.NoError(t, os.WriteFile(pf, []byte(`{"env":"staging"}`), 0o600))

		triggerWebhookTestSendYes = true
		triggerWebhookTestSendSample = "generic"
		triggerWebhookTestSendType = "deploy.done"
		triggerWebhookTestSendSubject = "svc/api"
		triggerWebhookTestSendPayloadFile = pf

		out := captureStdout(t, func() {
			require.NoError(t, runTriggerWebhookTestSend(triggerWebhookTestSendCmd, []string{epID}))
		})
		assert.Equal(t, 1, testSendHits)
		assert.True(t, gotReq.Confirm)
		assert.Equal(t, "generic", gotReq.Sample)
		assert.Equal(t, "deploy.done", gotReq.Type)
		assert.Equal(t, "svc/api", gotReq.Subject)
		assert.JSONEq(t, `{"env":"staging"}`, string(gotReq.Payload))
		assert.Contains(t, out, "ev-test-9790")
		assert.Contains(t, out, "TEST")
	})

	t.Run("interactive_tty_abort_skips_send", func(t *testing.T) {
		resetFlags()
		triggerWebhookTestSendIsTTY = func() bool { return true }
		triggerWebhookTestSendStdin = strings.NewReader("n\n")
		beforeHits := testSendHits
		require.NoError(t, runTriggerWebhookTestSend(triggerWebhookTestSendCmd, []string{epID}))
		assert.Equal(t, beforeHits, testSendHits)
		assert.GreaterOrEqual(t, simHits, 1)
	})

	t.Run("interactive_tty_confirm_sends", func(t *testing.T) {
		resetFlags()
		triggerWebhookTestSendIsTTY = func() bool { return true }
		triggerWebhookTestSendStdin = strings.NewReader("y\n")
		beforeHits := testSendHits
		out := captureStdout(t, func() {
			require.NoError(t, runTriggerWebhookTestSend(triggerWebhookTestSendCmd, []string{epID}))
		})
		assert.Equal(t, beforeHits+1, testSendHits)
		assert.Contains(t, out, "ev-test-9790")
	})

	t.Run("stdin_payload_without_yes_refused_even_on_tty", func(t *testing.T) {
		resetFlags()
		triggerWebhookTestSendIsTTY = func() bool { return true }
		triggerWebhookTestSendPayloadFile = "-"
		triggerWebhookTestSendStdin = strings.NewReader(`{"env":"staging"}`)
		beforeHits := testSendHits
		err := runTriggerWebhookTestSend(triggerWebhookTestSendCmd, []string{epID})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--yes is required")
		assert.Equal(t, beforeHits, testSendHits)
	})

	t.Run("stdin_payload_with_yes_succeeds", func(t *testing.T) {
		resetFlags()
		triggerWebhookTestSendIsTTY = func() bool { return false }
		triggerWebhookTestSendYes = true
		triggerWebhookTestSendPayloadFile = "-"
		triggerWebhookTestSendStdin = strings.NewReader(`{"env":"stdin"}`)
		beforeHits := testSendHits
		out := captureStdout(t, func() {
			require.NoError(t, runTriggerWebhookTestSend(triggerWebhookTestSendCmd, []string{epID}))
		})
		assert.Equal(t, beforeHits+1, testSendHits)
		assert.True(t, gotReq.Confirm)
		assert.JSONEq(t, `{"env":"stdin"}`, string(gotReq.Payload))
		assert.Contains(t, out, "ev-test-9790")
	})
}

func TestTriggerEventListAndHistoryCLI_TestBadge(t *testing.T) {
	const projID = "00000000-0000-4000-8000-000000000011"
	const trID = "00000000-0000-4000-8000-000000000033"

	now := time.Now().UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+projID+"/trigger-events":
			_ = json.NewEncoder(w).Encode(hubclient.ListTriggerEventsResponse{
				Events: []hubclient.TriggerEventSummary{
					{
						ID:         "ev-test-1111",
						Source:     hubclient.TriggerSourceSpec{Kind: "webhook", ID: "ep-1"},
						Type:       "webhook.received",
						Status:     "processed",
						Attributes: map[string]string{"test": "true"},
						ReceivedAt: now,
					},
					{
						ID:         "ev-real-2222",
						Source:     hubclient.TriggerSourceSpec{Kind: "webhook", ID: "ep-1"},
						Type:       "webhook.deploy",
						Status:     "processed",
						Attributes: map[string]string{},
						ReceivedAt: now,
					},
				},
				TotalCount: 2,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+projID+"/triggers/"+trID+"/history":
			_ = json.NewEncoder(w).Encode(hubclient.ListTriggerFiresResponse{
				Fires: []hubclient.TriggerFire{
					{
						ID:          "fire-test-1",
						TriggerID:   trID,
						EventID:     "ev-test-1111",
						ActionIndex: 0,
						ActionType:  "message",
						Status:      "fired",
						Test:        true,
						StartedAt:   now,
					},
					{
						ID:          "fire-real-2",
						TriggerID:   trID,
						EventID:     "ev-real-2222",
						ActionIndex: 0,
						ActionType:  "message",
						Status:      "fired",
						Test:        false,
						StartedAt:   now,
					},
				},
				TotalCount: 2,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origCtxFn := triggerHubContextFn
	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return &HubContext{Client: client, Endpoint: srv.URL}, projID, ctx, cancel, nil
	}
	t.Cleanup(func() { triggerHubContextFn = origCtxFn })

	outputFormat = ""
	evOut := captureStdout(t, func() {
		require.NoError(t, runTriggerEventList(triggerEventListCmd, nil))
	})
	assert.Contains(t, evOut, "webhook.received [TEST]")
	assert.NotContains(t, evOut, "webhook.deploy [TEST]")

	histOut := captureStdout(t, func() {
		require.NoError(t, runTriggerHistory(triggerHistoryCmd, []string{trID}))
	})
	assert.Contains(t, histOut, "ev-test- [TEST]")
	assert.NotContains(t, histOut, "ev-real- [TEST]")
}

func TestCLIMode_WebhookTestSendAllowed(t *testing.T) {
	assert.True(t, agentAllowed["trigger.webhook.test-send"], "trigger.webhook.test-send must be in agentAllowed (R2)")
	assert.True(t, windowsAllowed["trigger.webhook.test-send"], "trigger.webhook.test-send must be in windowsAllowed (R2)")
}
