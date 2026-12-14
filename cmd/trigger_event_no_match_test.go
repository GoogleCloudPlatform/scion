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
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
)

func TestTriggerEventGet_NoMatch_PrintsBlockAndSampledAndHiddenCount(t *testing.T) {
	fixedNow := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	t.Cleanup(clitime.SetNow(func() time.Time { return fixedNow }))

	evID := "11111111-1111-4111-8111-111111111111"
	evSampledID := "22222222-2222-4222-8222-222222222222"

	origOutput := outputFormat
	origPayloadOnly := triggerEventPayloadOnly
	origPayloadOut := triggerEventPayloadOut
	t.Cleanup(func() {
		outputFormat = origOutput
		triggerEventPayloadOnly = origPayloadOnly
		triggerEventPayloadOut = origPayloadOut
	})
	outputFormat = ""
	triggerEventPayloadOnly = false
	triggerEventPayloadOut = ""

	withMockTriggerHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/trigger-events/" + evID:
			_, _ = w.Write([]byte(`{
				"id": "` + evID + `",
				"projectId": "proj-1",
				"source": {"kind": "webhook", "id": "ep-1"},
				"type": "webhook.received",
				"subject": "webhook:ep-1",
				"dedupKey": "d-1",
				"occurredAt": "2026-12-13T14:59:00Z",
				"receivedAt": "2026-12-13T14:59:00Z",
				"payloadBytes": 2,
				"status": "processed",
				"matchCount": 0,
				"fireCount": 0,
				"createdAt": "2026-12-13T14:59:00Z",
				"payload": {},
				"noMatch": {
					"v": 1,
					"evaluated": 6,
					"truncated": true,
					"candidates": [
						{
							"trigger_id": "tr-1",
							"revision": 12,
							"outcome": "no_match",
							"reason": "element_false",
							"types": {"match": true},
							"rejected_by": {"i": 2, "class": "false", "reason": "false"}
						}
					],
					"hiddenCount": 2
				}
			}`))
		case "/api/v1/projects/proj-1/trigger-events/" + evSampledID:
			_, _ = w.Write([]byte(`{
				"id": "` + evSampledID + `",
				"projectId": "proj-1",
				"source": {"kind": "webhook", "id": "ep-1"},
				"type": "webhook.received",
				"subject": "webhook:ep-1",
				"dedupKey": "d-2",
				"occurredAt": "2026-12-13T14:59:00Z",
				"receivedAt": "2026-12-13T14:59:00Z",
				"payloadBytes": 2,
				"status": "processed",
				"matchCount": 0,
				"fireCount": 0,
				"createdAt": "2026-12-13T14:59:00Z",
				"payload": {},
				"noMatch": {"v": 1, "evaluated": 4, "sampled": true}
			}`))
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	out := captureStdout(t, func() {
		require.NoError(t, runTriggerEventGet(triggerEventGetCmd, []string{evID}))
	})
	assert.Contains(t, out, "Why nothing fired:")
	assert.Contains(t, out, "Evaluated 6 candidate(s) (showing top 1):")
	assert.Contains(t, out, "tr-1 (rev 12): element_false [element #2 false (false)]")
	assert.Contains(t, out, "(2 additional candidate(s) hidden from this agent)")

	outSampled := captureStdout(t, func() {
		require.NoError(t, runTriggerEventGet(triggerEventGetCmd, []string{evSampledID}))
	})
	assert.Contains(t, outSampled, "Why nothing fired:")
	assert.Contains(t, outSampled, "sampled: per-source trace limit reached; 4 candidate(s) evaluated")
}

func TestTriggerEventGet_NoMatch_AbsentLeavesOutputUnchanged(t *testing.T) {
	fixedNow := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	t.Cleanup(clitime.SetNow(func() time.Time { return fixedNow }))

	evID := "33333333-3333-4333-8333-333333333333"

	origOutput := outputFormat
	origPayloadOnly := triggerEventPayloadOnly
	origPayloadOut := triggerEventPayloadOut
	t.Cleanup(func() {
		outputFormat = origOutput
		triggerEventPayloadOnly = origPayloadOnly
		triggerEventPayloadOut = origPayloadOut
	})
	outputFormat = ""
	triggerEventPayloadOnly = false
	triggerEventPayloadOut = ""

	withMockTriggerHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects/proj-1/trigger-events/"+evID {
			_, _ = w.Write([]byte(`{
				"id": "` + evID + `",
				"projectId": "proj-1",
				"source": {"kind": "webhook", "id": "ep-1"},
				"type": "webhook.received",
				"subject": "webhook:ep-1",
				"dedupKey": "d-3",
				"occurredAt": "2026-12-13T14:59:00Z",
				"receivedAt": "2026-12-13T14:59:00Z",
				"payloadBytes": 2,
				"status": "processed",
				"matchCount": 0,
				"fireCount": 0,
				"createdAt": "2026-12-13T14:59:00Z",
				"payload": {}
			}`))
			return
		}
		http.NotFound(w, r)
	}, hubsync.CredentialKindOAuth)

	out := captureStdout(t, func() {
		require.NoError(t, runTriggerEventGet(triggerEventGetCmd, []string{evID}))
	})
	assert.NotContains(t, out, "Why nothing fired:")
}
