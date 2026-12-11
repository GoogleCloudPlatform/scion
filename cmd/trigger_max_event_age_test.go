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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTriggerMaxEventAge(t *testing.T) {
	cases := []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{raw: "0", want: 0},
		{raw: "0s", want: 0},
		{raw: "60s", want: 60},
		{raw: "1m", want: 60},
		{raw: "30m", want: 1800},
		{raw: "2h", want: 7200},
		{raw: "24h", want: 86400},
		{raw: "59s", wantErr: true},
		{raw: "86401s", wantErr: true},
		{raw: "25h", wantErr: true},
		{raw: "1500ms", wantErr: true},
		{raw: "notaduration", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := parseTriggerMaxEventAge(tc.raw)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func TestTriggerMaxEventAge_CLIRoundTrip(t *testing.T) {
	const (
		projID = "proj-max-age"
		trigID = "11111111-2222-3333-4444-555555555555"
		epID   = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	)

	var (
		gotCreateBody map[string]any
		gotPatchBody  map[string]any
		storedAge     int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+projID+"/webhook-endpoints":
			_ = json.NewEncoder(w).Encode(hubclient.ListWebhookEndpointsResponse{
				Endpoints: []hubclient.WebhookEndpoint{{ID: epID, Name: "ci-hook", ProjectID: projID, Status: "active"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/"+projID+"/triggers":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotCreateBody))
			if v, ok := gotCreateBody["maxEventAgeSeconds"].(float64); ok {
				storedAge = int(v)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.Trigger{
				ID:                 trigID,
				ProjectID:          projID,
				Name:               "stale-guard",
				Status:             "active",
				Revision:           1,
				MaxEventAgeSeconds: storedAge,
				Source:             hubclient.TriggerSourceSpec{Kind: "webhook", ID: epID},
				Match:              hubclient.TriggerMatchSpec{Types: []string{"webhook.received"}},
				Actions:            []hubclient.TriggerActionSpec{{Type: "dispatch_agent", Template: "developer", Task: "run"}},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/projects/"+projID+"/triggers/"+trigID:
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotPatchBody))
			if v, ok := gotPatchBody["maxEventAgeSeconds"].(float64); ok {
				storedAge = int(v)
			}
			_ = json.NewEncoder(w).Encode(hubclient.Trigger{
				ID:                 trigID,
				ProjectID:          projID,
				Name:               "stale-guard",
				Status:             "active",
				Revision:           2,
				MaxEventAgeSeconds: storedAge,
				Source:             hubclient.TriggerSourceSpec{Kind: "webhook", ID: epID},
				Match:              hubclient.TriggerMatchSpec{Types: []string{"webhook.received"}},
				Actions:            []hubclient.TriggerActionSpec{{Type: "dispatch_agent", Template: "developer", Task: "run"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+projID+"/triggers/"+trigID:
			_ = json.NewEncoder(w).Encode(hubclient.Trigger{
				ID:                 trigID,
				ProjectID:          projID,
				Name:               "stale-guard",
				Status:             "active",
				Revision:           2,
				MaxEventAgeSeconds: storedAge,
				Source:             hubclient.TriggerSourceSpec{Kind: "webhook", ID: epID},
				Match:              hubclient.TriggerMatchSpec{Types: []string{"webhook.received"}},
				Actions:            []hubclient.TriggerActionSpec{{Type: "dispatch_agent", Template: "developer", Task: "run"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origFn := triggerHubContextFn
	t.Cleanup(func() { triggerHubContextFn = origFn })
	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return &HubContext{Client: client, Endpoint: srv.URL}, projID, ctx, cancel, nil
	}

	assert.NotNil(t, triggerCreateCmd.Flags().Lookup("max-event-age"))
	assert.NotNil(t, triggerUpdateCmd.Flags().Lookup("max-event-age"))

	// Create with --max-event-age 2h via buildCreateTriggerRequestWithAllFlags -> maxEventAgeSeconds: 7200.
	origName := triggerName
	origWebhook := triggerWebhookRef
	origGitHub := triggerGitHubSource
	origChat := triggerChatRef
	origMatchTypes := triggerMatchTypes
	origWhere := triggerWhereRules
	origWhereFile := triggerWhereFile
	origAction := triggerAction
	origDispatch := triggerDispatch
	origSubject := triggerSubjectExpr
	origOnSubject := triggerOnSubject
	origCoalesce := triggerCoalesceWindow
	origMaxFires := triggerMaxFiresPerMinute
	origMaxConcurrent := triggerMaxConcurrent
	origMaxEventAge := triggerMaxEventAge
	origNotifyUser := triggerNotifyUser
	origNotifyAgent := triggerNotifyAgent
	origNotifyOn := triggerNotifyOn
	t.Cleanup(func() {
		triggerName = origName
		triggerWebhookRef = origWebhook
		triggerGitHubSource = origGitHub
		triggerChatRef = origChat
		triggerMatchTypes = origMatchTypes
		triggerWhereRules = origWhere
		triggerWhereFile = origWhereFile
		triggerAction = origAction
		triggerDispatch = origDispatch
		triggerSubjectExpr = origSubject
		triggerOnSubject = origOnSubject
		triggerCoalesceWindow = origCoalesce
		triggerMaxFiresPerMinute = origMaxFires
		triggerMaxConcurrent = origMaxConcurrent
		triggerMaxEventAge = origMaxEventAge
		triggerNotifyUser = origNotifyUser
		triggerNotifyAgent = origNotifyAgent
		triggerNotifyOn = origNotifyOn
	})

	triggerName = "stale-guard"
	triggerWebhookRef = epID
	triggerGitHubSource = false
	triggerChatRef = ""
	triggerMatchTypes = []string{"webhook.received"}
	triggerWhereRules = nil
	triggerWhereFile = ""
	triggerAction = "dispatch_agent"
	triggerDispatch = dispatchAgentFlagValues{
		template: "developer",
		task:     "run",
	}
	triggerSubjectExpr = ""
	triggerOnSubject = ""
	triggerCoalesceWindow = ""
	triggerMaxFiresPerMinute = 0
	triggerMaxConcurrent = 0
	triggerMaxEventAge = "2h"
	triggerNotifyUser = true
	triggerNotifyAgent = ""
	triggerNotifyOn = nil

	req, _, err := buildCreateTriggerRequestWithAllFlags(false, true, false, false, false)
	require.NoError(t, err)
	require.NotNil(t, req.MaxEventAgeSeconds)
	assert.Equal(t, 7200, *req.MaxEventAgeSeconds)

	created, err := client.Triggers(projID).Create(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, 7200, created.MaxEventAgeSeconds)
	assert.Equal(t, float64(7200), gotCreateBody["maxEventAgeSeconds"])

	// Update with --max-event-age 30m -> maxEventAgeSeconds: 1800.
	origUpdateMaxEventAge := triggerUpdateMaxEventAge
	t.Cleanup(func() {
		triggerUpdateMaxEventAge = origUpdateMaxEventAge
		_ = triggerUpdateCmd.Flags().Set("max-event-age", "")
		triggerUpdateCmd.Flags().Lookup("max-event-age").Changed = false
	})
	require.NoError(t, triggerUpdateCmd.Flags().Set("max-event-age", "30m"))
	_ = captureStdout(t, func() {
		require.NoError(t, runTriggerUpdate(triggerUpdateCmd, []string{trigID}))
	})
	assert.Equal(t, float64(1800), gotPatchBody["maxEventAgeSeconds"])

	// Get displays Max Age aligned with neighboring detail labels.
	getOut := captureStdout(t, func() {
		require.NoError(t, runTriggerGet(triggerGetCmd, []string{trigID}))
	})
	assert.Contains(t, getOut, "  Max Age:     30m0s\n")
}
