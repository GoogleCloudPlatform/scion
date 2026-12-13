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

func TestTriggerSimulateCmd_JSONAndText(t *testing.T) {
	const (
		projectID = "11111111-1111-1111-1111-111111111111"
		eventID   = "22222222-2222-2222-2222-222222222222"
		trigID    = "33333333-3333-3333-3333-333333333333"
	)

	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	var gotReq hubclient.SimulateTriggersRequest

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/projects/"+projectID+"/triggers/simulate", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.SimulateTriggersResponse{
			Event: hubclient.SimulateEventSummary{
				ID:         eventID,
				Type:       "deploy.started",
				Subject:    "svc/api",
				Source:     hubclient.TriggerSourceSpec{Kind: "webhook", ID: "ep-1"},
				Synthetic:  false,
				ReceivedAt: &now,
			},
			Candidates: []hubclient.CandidateTrace{
				{
					Trigger:        hubclient.CandidateTriggerRef{ID: trigID, Name: "deploy-rule", Revision: 3, Status: "active"},
					Types:          hubclient.CandidateTypesResult{Match: true},
					Elements:       []hubclient.CandidateRuleElement{{Index: 1, Dialect: "cel", Class: "matched", DurationMs: 1}},
					MatchedThrough: "1/1",
					DecidedDialect: "cel",
					Outcome:        "matched",
					Subject:        &hubclient.CandidateSubjectTrace{Value: "svc/api", Mode: "skip", Preview: "free"},
					Actions:        []hubclient.CandidateActionTrace{{Index: 0, Type: "dispatch_agent", Validate: "ok", Authority: "ok", Note: "would create agent from template default"}},
					Limits:         &hubclient.CandidateLimitsTrace{Rate: "ok", Concurrency: "ok"},
				},
			},
			Notes:        []string{"rules changed since this event; trace reflects current rules"},
			BudgetUsedMs: 1,
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origFn := triggerHubContextFn
	t.Cleanup(func() { triggerHubContextFn = origFn })
	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return &HubContext{Client: client}, projectID, ctx, cancel, nil
	}

	origEvent := triggerSimulateEventRef
	origTriggers := triggerSimulateTriggers
	origFormat := triggerSimulateFormat
	origIncludeValues := triggerSimulateIncludeValues
	t.Cleanup(func() {
		triggerSimulateEventRef = origEvent
		triggerSimulateTriggers = origTriggers
		triggerSimulateFormat = origFormat
		triggerSimulateIncludeValues = origIncludeValues
		_ = triggerSimulateCmd.Flags().Set("include-values", "false")
		if f := triggerSimulateCmd.Flags().Lookup("include-values"); f != nil {
			f.Changed = false
		}
	})

	// JSON output via --format json (include-values omitted -> nil)
	triggerSimulateEventRef = eventID
	triggerSimulateTriggers = []string{trigID}
	triggerSimulateFormat = "json"
	if f := triggerSimulateCmd.Flags().Lookup("include-values"); f != nil {
		f.Changed = false
	}

	var runErr error
	jsonOut := captureStdout(t, func() {
		runErr = runTriggerSimulate(triggerSimulateCmd, nil)
	})
	require.NoError(t, runErr)
	assert.Equal(t, eventID, gotReq.EventID)
	assert.Equal(t, []string{trigID}, gotReq.TriggerIDs)
	assert.Nil(t, gotReq.IncludeValues, "omitting --include-values must leave IncludeValues nil for server defaults")

	// Explicit --include-values=true sends IncludeValues=true
	require.NoError(t, triggerSimulateCmd.Flags().Set("include-values", "true"))
	_ = captureStdout(t, func() {
		runErr = runTriggerSimulate(triggerSimulateCmd, nil)
	})
	require.NoError(t, runErr)
	require.NotNil(t, gotReq.IncludeValues)
	assert.True(t, *gotReq.IncludeValues)

	// Explicit --include-values=false sends IncludeValues=false
	require.NoError(t, triggerSimulateCmd.Flags().Set("include-values", "false"))
	_ = captureStdout(t, func() {
		runErr = runTriggerSimulate(triggerSimulateCmd, nil)
	})
	require.NoError(t, runErr)
	require.NotNil(t, gotReq.IncludeValues)
	assert.False(t, *gotReq.IncludeValues)

	var decoded hubclient.SimulateTriggersResponse
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &decoded))
	assert.Equal(t, eventID, decoded.Event.ID)
	require.Len(t, decoded.Candidates, 1)
	assert.Equal(t, "matched", decoded.Candidates[0].Outcome)

	// Human text output via --format text
	triggerSimulateFormat = "text"
	textOut := captureStdout(t, func() {
		runErr = runTriggerSimulate(triggerSimulateCmd, nil)
	})
	require.NoError(t, runErr)
	assert.Contains(t, textOut, "Event: deploy.started (webhook:ep-1)")
	assert.Contains(t, textOut, "deploy-rule")
	assert.Contains(t, textOut, "matched")
	assert.Contains(t, textOut, "rules changed since this event")
	assert.Contains(t, textOut, "would create agent from template default")
}

func TestTriggerSimulateCmd_ValidationErrors(t *testing.T) {
	origEvent := triggerSimulateEventRef
	origEndpoint := triggerSimulateEndpointRef
	origSample := triggerSimulateSample
	origPayloadFile := triggerSimulatePayloadFile
	origType := triggerSimulateType
	origSubject := triggerSimulateSubject
	origFormat := triggerSimulateFormat
	t.Cleanup(func() {
		triggerSimulateEventRef = origEvent
		triggerSimulateEndpointRef = origEndpoint
		triggerSimulateSample = origSample
		triggerSimulatePayloadFile = origPayloadFile
		triggerSimulateType = origType
		triggerSimulateSubject = origSubject
		triggerSimulateFormat = origFormat
	})

	triggerSimulateEventRef = ""
	triggerSimulateEndpointRef = ""
	triggerSimulateSample = ""
	triggerSimulatePayloadFile = ""
	triggerSimulateType = ""
	triggerSimulateSubject = ""
	triggerSimulateFormat = "text"
	err := runTriggerSimulate(triggerSimulateCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "either --event or --endpoint is required")

	// Mutual exclusion: both --event and --endpoint
	triggerSimulateEventRef = "22222222-2222-2222-2222-222222222222"
	triggerSimulateEndpointRef = "33333333-3333-3333-3333-333333333333"
	err = runTriggerSimulate(triggerSimulateCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")

	// Synthetic-only flags with --event
	triggerSimulateEndpointRef = ""
	triggerSimulateSample = "generic"
	err = runTriggerSimulate(triggerSimulateCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "can only be used with --endpoint")

	triggerSimulateSample = ""
	triggerSimulateFormat = "yaml"
	err = runTriggerSimulate(triggerSimulateCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --format")
}

func TestTriggerSimulateCmd_EndpointAndPayloadFileFlags(t *testing.T) {
	const (
		projectID  = "proj-sim-ep"
		endpointID = "33333333-3333-3333-3333-333333333333"
	)

	var gotReq hubclient.SimulateTriggersRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/webhook-endpoints/") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.WebhookEndpoint{
				ID:        endpointID,
				ProjectID: projectID,
				Name:      "my-hook",
			})
			return
		}
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/api/v1/projects/"+projectID+"/triggers/simulate", r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.SimulateTriggersResponse{
			Event: hubclient.SimulateEventSummary{
				Type:      "webhook.deploy.started",
				Subject:   "webhook:" + endpointID + "/api",
				Source:    hubclient.TriggerSourceSpec{Kind: "webhook", ID: endpointID},
				Synthetic: true,
			},
			Candidates: []hubclient.CandidateTrace{},
		})
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origCtxFn := triggerHubContextFn
	origEvent := triggerSimulateEventRef
	origEndpoint := triggerSimulateEndpointRef
	origSample := triggerSimulateSample
	origPayloadFile := triggerSimulatePayloadFile
	origType := triggerSimulateType
	origSubject := triggerSimulateSubject
	origTriggers := triggerSimulateTriggers
	origFormat := triggerSimulateFormat
	t.Cleanup(func() {
		triggerHubContextFn = origCtxFn
		triggerSimulateEventRef = origEvent
		triggerSimulateEndpointRef = origEndpoint
		triggerSimulateSample = origSample
		triggerSimulatePayloadFile = origPayloadFile
		triggerSimulateType = origType
		triggerSimulateSubject = origSubject
		triggerSimulateTriggers = origTriggers
		triggerSimulateFormat = origFormat
	})

	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithCancel(context.Background())
		return &HubContext{Client: client}, projectID, ctx, cancel, nil
	}

	payloadPath := filepath.Join(t.TempDir(), "payload.json")
	require.NoError(t, os.WriteFile(payloadPath, []byte(`{"env":"prod","commit":"abc"}`), 0o600))

	triggerSimulateEventRef = ""
	triggerSimulateEndpointRef = endpointID
	triggerSimulateSample = "generic"
	triggerSimulatePayloadFile = payloadPath
	triggerSimulateType = "deploy.started"
	triggerSimulateSubject = "api"
	triggerSimulateTriggers = nil
	triggerSimulateFormat = "json"

	var runErr error
	out := captureStdout(t, func() {
		runErr = runTriggerSimulate(triggerSimulateCmd, nil)
	})
	require.NoError(t, runErr)
	require.NotNil(t, gotReq.Source)
	assert.Equal(t, "webhook", gotReq.Source.Kind)
	assert.Equal(t, endpointID, gotReq.Source.ID)
	assert.Equal(t, "generic", gotReq.Sample)
	assert.Equal(t, "deploy.started", gotReq.Type)
	assert.Equal(t, "api", gotReq.Subject)
	assert.JSONEq(t, `{"env":"prod","commit":"abc"}`, string(gotReq.Payload))
	assert.Contains(t, out, `"synthetic": true`)

	// Oversized payload file rejected client-side.
	bigPath := filepath.Join(t.TempDir(), "big.json")
	require.NoError(t, os.WriteFile(bigPath, []byte(`{"x":"`+strings.Repeat("a", triggerSimulateMaxPayloadFileBytes+10)+`"}`), 0o600))
	triggerSimulatePayloadFile = bigPath
	err = runTriggerSimulate(triggerSimulateCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum size")
}

func TestTriggerSimulateCmd_AgentModeAndWindowsGate(t *testing.T) {
	assert.True(t, agentAllowed["trigger.simulate"], "trigger.simulate must be allowed in agent mode")
	assert.True(t, windowsAllowed["trigger.simulate"], "trigger.simulate must be allowed on Windows")
}
