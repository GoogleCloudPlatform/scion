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
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestR44Oracle_CLITriggerEventGetAndHistoryShowFacts proves Scope 2 for the CLI:
// `scion trigger event get` and `scion trigger history` display the stored
// projected facts snapshot in both JSON and text output.
func TestR44Oracle_CLITriggerEventGetAndHistoryShowFacts(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	t.Cleanup(clitime.SetNow(func() time.Time { return fixedNow }))

	evID := "11111111-1111-4111-8111-111111111111"
	trID := "22222222-2222-4222-8222-222222222222"
	fireID := "33333333-3333-4333-8333-333333333333"
	convID := "44444444-4444-4444-8444-444444444444"
	factsJSON := `{"actor":{"id":"u-1","kind":"user","slug":"alice"},"message":{"body":"deploy now","body_source":"persisted","kind":"text","origin":"user","type":"chat"}}`

	origOutput := outputFormat
	origPayloadOnly := triggerEventPayloadOnly
	origPayloadOut := triggerEventPayloadOut
	origHistLimit := triggerHistoryLimit
	origHistCursor := triggerHistoryCursor
	origHistVerbose := triggerHistoryVerbose
	t.Cleanup(func() {
		outputFormat = origOutput
		triggerEventPayloadOnly = origPayloadOnly
		triggerEventPayloadOut = origPayloadOut
		triggerHistoryLimit = origHistLimit
		triggerHistoryCursor = origHistCursor
		triggerHistoryVerbose = origHistVerbose
	})

	withMockTriggerHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/trigger-events/"+evID:
			_, _ = w.Write([]byte(`{
				"id": "` + evID + `",
				"projectId": "proj-1",
				"source": {"kind": "chat", "id": "` + convID + `"},
				"type": "chat.message.text",
				"subject": "chat:` + convID + `",
				"dedupKey": "msg-1",
				"occurredAt": "2026-12-06T03:59:00Z",
				"receivedAt": "2026-12-06T03:59:00Z",
				"attributes": {"kind": "text", "origin": "user"},
				"payloadBytes": 21,
				"status": "processed",
				"matchCount": 1,
				"fireCount": 1,
				"createdAt": "2026-12-06T03:59:00Z",
				"payload": {"body": "deploy now"},
				"facts": ` + factsJSON + `
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/triggers/"+trID+"/history":
			_, _ = w.Write([]byte(`{
				"fires": [{
					"id": "` + fireID + `",
					"triggerId": "` + trID + `",
					"eventId": "` + evID + `",
					"projectId": "proj-1",
					"actionIndex": 0,
					"actionType": "message",
					"status": "fired",
					"startedAt": "2026-12-06T03:59:01Z",
					"facts": ` + factsJSON + `
				}],
				"totalCount": 1,
				"serverTime": "2026-12-06T04:00:00Z"
			}`))
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	// 1. `scion trigger event get <id>` text output shows Facts section.
	outputFormat = ""
	triggerEventPayloadOnly = false
	triggerEventPayloadOut = ""
	evTextOut := captureStdout(t, func() {
		require.NoError(t, runTriggerEventGet(triggerEventGetCmd, []string{evID}))
	})
	assert.Contains(t, evTextOut, "Facts:")
	assert.Contains(t, evTextOut, `"slug": "alice"`)
	assert.Contains(t, evTextOut, `"body_source": "persisted"`)

	// 2. `scion trigger event get <id> --format json` includes facts.
	outputFormat = "json"
	evJSONOut := captureStdout(t, func() {
		require.NoError(t, runTriggerEventGet(triggerEventGetCmd, []string{evID}))
	})
	var evDetailMap map[string]any
	require.NoError(t, json.Unmarshal([]byte(evJSONOut), &evDetailMap))
	require.Contains(t, evDetailMap, "facts", "JSON output of trigger event get must include facts")
	evFactsBytes, err := json.Marshal(evDetailMap["facts"])
	require.NoError(t, err)
	assert.JSONEq(t, factsJSON, string(evFactsBytes))

	// 3. `scion trigger history <id>` text output shows Facts section.
	outputFormat = ""
	triggerHistoryLimit = 0
	triggerHistoryCursor = ""
	triggerHistoryVerbose = false
	histTextOut := captureStdout(t, func() {
		require.NoError(t, runTriggerHistory(triggerHistoryCmd, []string{trID}))
	})
	assert.Contains(t, histTextOut, "Facts (33333333):")
	assert.Contains(t, histTextOut, `"slug": "alice"`)

	// 4. `scion trigger history <id> --format json` includes fire.facts.
	outputFormat = "json"
	histJSONOut := captureStdout(t, func() {
		require.NoError(t, runTriggerHistory(triggerHistoryCmd, []string{trID}))
	})
	var histMap map[string]any
	require.NoError(t, json.Unmarshal([]byte(histJSONOut), &histMap))
	fires := histMap["fires"].([]any)
	require.Len(t, fires, 1)
	fireMap := fires[0].(map[string]any)
	require.Contains(t, fireMap, "facts", "JSON output of trigger history must include fire.facts")
	fireFactsBytes, err := json.Marshal(fireMap["facts"])
	require.NoError(t, err)
	assert.JSONEq(t, factsJSON, string(fireFactsBytes))
}
