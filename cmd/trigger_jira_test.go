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

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetTriggerJiraFlags(t *testing.T) {
	t.Helper()
	origFormat := outputFormat
	origJSON := outputJSONFlag
	origEnable := triggerJiraSettingsEnable
	origDisable := triggerJiraSettingsDisable
	t.Cleanup(func() {
		outputFormat = origFormat
		outputJSONFlag = origJSON
		triggerJiraSettingsEnable = origEnable
		triggerJiraSettingsDisable = origDisable
	})
	outputFormat = ""
	outputJSONFlag = false
	triggerJiraSettingsEnable = false
	triggerJiraSettingsDisable = false
}

func TestTriggerJiraStatus_TextAndJSON(t *testing.T) {
	resetTriggerJiraFlags(t)

	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/jira":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: true,
				Linked:          true,
				Warnings: []string{
					`trigger "mention-bot" uses preset jira.asa_mentioned with a previous Atlassian service account; recompile preset to match the current assigned Atlassian service account`,
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/jira":
			_ = json.NewEncoder(w).Encode(hubclient.ProjectJiraStatus{
				SiteConfigured:  true,
				CloudIDResolved: true,
				SiteURL:         "https://acme.atlassian.net",
				CloudID:         "cloud-1",
				Linked:          true,
				AccessLevel:     "read_write",
				TriggersEnabled: true,
				EffectiveReady:  true,
				ServiceAccount: &hubclient.JiraAssignedASASummary{
					ID:          "asa-1",
					Name:        "eng-asa",
					DisplayName: "Eng ASA",
					AccountID:   "712020:asa-1",
					Status:      hubclient.JiraServiceAccountStatus{State: "ok"},
				},
				Bindings: []hubclient.JiraProjectBinding{
					{JiraProjectID: "10000", JiraProjectKey: "ENG", State: "ok"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, hubsync.CredentialKindOAuth)

	var runErr error
	stdout := captureStdout(t, func() {
		runErr = runTriggerJiraStatus(triggerJiraStatusCmd, nil)
	})
	require.NoError(t, runErr)
	assert.Contains(t, stdout, "Jira Trigger Status:")
	assert.Contains(t, stdout, "Linked:           true")
	assert.Contains(t, stdout, "Triggers Enabled: true")
	assert.Contains(t, stdout, "Readiness:        ready")
	assert.Contains(t, stdout, "https://acme.atlassian.net")
	assert.Contains(t, stdout, "eng-asa (ok)")
	assert.Contains(t, stdout, "ENG")
	assert.Contains(t, stdout, "recompile preset")

	// JSON output mode
	outputJSONFlag = true
	stdout = captureStdout(t, func() {
		runErr = runTriggerJiraStatus(triggerJiraStatusCmd, nil)
	})
	require.NoError(t, runErr)
	var decoded triggerJiraStatusOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &decoded))
	assert.Equal(t, "proj-1", decoded.ProjectID)
	assert.True(t, decoded.TriggersEnabled)
	assert.True(t, decoded.Linked)
	require.Len(t, decoded.Warnings, 1)
	assert.Contains(t, decoded.Warnings[0], "recompile preset")
	require.NotNil(t, decoded.Jira)
	assert.Equal(t, "https://acme.atlassian.net", decoded.Jira.SiteURL)
}

func TestTriggerJiraStatus_ReadinessDisplayStates(t *testing.T) {
	cases := []struct {
		name      string
		settings  hubclient.ProjectJiraTriggerSettings
		jira      hubclient.ProjectJiraStatus
		wantReady string
		wantExtra []string
	}{
		{
			name: "linked and enabled with zero bindings is not ready",
			settings: hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: true,
				Linked:          true,
			},
			jira: hubclient.ProjectJiraStatus{
				SiteConfigured:  true,
				CloudIDResolved: true,
				SiteURL:         "https://acme.atlassian.net",
				Linked:          true,
				TriggersEnabled: true,
				EffectiveReady:  true,
				Bindings:        nil,
			},
			wantReady: "Readiness:        not ready (no Jira project bindings)",
			wantExtra: []string{"Bindings:         (none)"},
		},
		{
			name: "linked and enabled with all healthy bindings is ready",
			settings: hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: true,
				Linked:          true,
			},
			jira: hubclient.ProjectJiraStatus{
				SiteConfigured:  true,
				CloudIDResolved: true,
				SiteURL:         "https://acme.atlassian.net",
				Linked:          true,
				TriggersEnabled: true,
				EffectiveReady:  true,
				Bindings: []hubclient.JiraProjectBinding{
					{JiraProjectID: "10000", JiraProjectKey: "ENG", State: "ok"},
					{JiraProjectID: "10001", JiraProjectKey: "OPS", State: "ok"},
				},
			},
			wantReady: "Readiness:        ready",
			wantExtra: []string{"Bindings:         ENG, OPS"},
		},
		{
			name: "linked and enabled with partial healthy bindings is partial",
			settings: hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: true,
				Linked:          true,
			},
			jira: hubclient.ProjectJiraStatus{
				SiteConfigured:  true,
				CloudIDResolved: true,
				SiteURL:         "https://acme.atlassian.net",
				Linked:          true,
				TriggersEnabled: true,
				EffectiveReady:  true,
				Bindings: []hubclient.JiraProjectBinding{
					{JiraProjectID: "10000", JiraProjectKey: "ENG", State: "ok"},
					{JiraProjectID: "10001", JiraProjectKey: "OPS", State: "proof_failed"},
				},
			},
			wantReady: "Readiness:        partial (1/2 bindings ok)",
			wantExtra: []string{"Bindings:         ENG, OPS [proof_failed]"},
		},
		{
			name: "linked with triggers disabled is not ready",
			settings: hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: false,
				Linked:          true,
			},
			jira: hubclient.ProjectJiraStatus{
				SiteConfigured:  true,
				CloudIDResolved: true,
				SiteURL:         "https://acme.atlassian.net",
				Linked:          true,
				TriggersEnabled: false,
				EffectiveReady:  true,
				Bindings: []hubclient.JiraProjectBinding{
					{JiraProjectID: "10000", JiraProjectKey: "ENG", State: "ok"},
				},
			},
			wantReady: "Readiness:        not ready (triggers disabled)",
		},
		{
			name: "unlinked project is not ready",
			settings: hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: false,
				Linked:          false,
			},
			jira: hubclient.ProjectJiraStatus{
				SiteConfigured:  true,
				CloudIDResolved: true,
				SiteURL:         "https://acme.atlassian.net",
				Linked:          false,
				TriggersEnabled: false,
				EffectiveReady:  false,
			},
			wantReady: "Readiness:        not ready (not linked)",
		},
		{
			name: "linked and enabled with effective ready false is not ready",
			settings: hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: true,
				Linked:          true,
			},
			jira: hubclient.ProjectJiraStatus{
				SiteConfigured:  true,
				CloudIDResolved: true,
				SiteURL:         "https://acme.atlassian.net",
				Linked:          true,
				TriggersEnabled: true,
				EffectiveReady:  false,
				Bindings: []hubclient.JiraProjectBinding{
					{JiraProjectID: "10000", JiraProjectKey: "ENG", State: "proof_failed"},
				},
			},
			wantReady: "Readiness:        not ready",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetTriggerJiraFlags(t)
			withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/jira":
					_ = json.NewEncoder(w).Encode(tc.settings)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/jira":
					_ = json.NewEncoder(w).Encode(tc.jira)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}, hubsync.CredentialKindOAuth)

			var runErr error
			stdout := captureStdout(t, func() {
				runErr = runTriggerJiraStatus(triggerJiraStatusCmd, nil)
			})
			require.NoError(t, runErr)
			assert.Contains(t, stdout, tc.wantReady)
			if tc.wantReady != "Readiness:        ready" {
				assert.NotContains(t, stdout, "Readiness:        ready\n")
			}
			for _, extra := range tc.wantExtra {
				assert.Contains(t, stdout, extra)
			}
		})
	}
}

func TestTriggerJiraStatus_BestEffortJiraLink404(t *testing.T) {
	resetTriggerJiraFlags(t)

	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/trigger-sources/jira" {
			_ = json.NewEncoder(w).Encode(hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: false,
				Linked:          false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}, hubsync.CredentialKindOAuth)

	var runErr error
	stderr := captureStderr(t, func() {
		stdout := captureStdout(t, func() {
			runErr = runTriggerJiraStatus(triggerJiraStatusCmd, nil)
		})
		assert.Contains(t, stdout, "Linked:           false")
		assert.Contains(t, stdout, "Triggers Enabled: false")
	})
	require.NoError(t, runErr)
	assert.Empty(t, stderr, "404 on best-effort project Jira read model should be ignored silently")
}

func TestTriggerJiraSettings_ViewEnableDisableAndMutualExclusion(t *testing.T) {
	resetTriggerJiraFlags(t)

	var putBodies []hubclient.UpdateProjectJiraTriggerSettingsRequest
	currentEnabled := false

	withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/projects/proj-1/trigger-sources/jira" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: currentEnabled,
				Linked:          true,
			})
		case http.MethodPut:
			var req hubclient.UpdateProjectJiraTriggerSettingsRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			putBodies = append(putBodies, req)
			if req.TriggersEnabled != nil {
				currentEnabled = *req.TriggersEnabled
			}
			_ = json.NewEncoder(w).Encode(hubclient.ProjectJiraTriggerSettings{
				TriggersEnabled: currentEnabled,
				Linked:          true,
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}, hubsync.CredentialKindOAuth)

	// 1. Both --enable and --disable -> usage error.
	triggerJiraSettingsEnable = true
	triggerJiraSettingsDisable = true
	err := runTriggerJiraSettings(triggerJiraSettingsCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be used together")
	assert.Empty(t, putBodies)

	// 2. No flags -> GET current settings.
	triggerJiraSettingsEnable = false
	triggerJiraSettingsDisable = false
	stdout := captureStdout(t, func() {
		err = runTriggerJiraSettings(triggerJiraSettingsCmd, nil)
	})
	require.NoError(t, err)
	assert.Contains(t, stdout, "Jira trigger source settings:")
	assert.Contains(t, stdout, "Triggers Enabled: false")
	assert.Empty(t, putBodies)

	// 3. --enable -> PUT triggers_enabled=true.
	triggerJiraSettingsEnable = true
	stdout = captureStdout(t, func() {
		err = runTriggerJiraSettings(triggerJiraSettingsCmd, nil)
	})
	require.NoError(t, err)
	assert.Contains(t, stdout, "Updated Jira trigger source settings:")
	assert.Contains(t, stdout, "Triggers Enabled: true")
	require.Len(t, putBodies, 1)
	require.NotNil(t, putBodies[0].TriggersEnabled)
	assert.True(t, *putBodies[0].TriggersEnabled)

	// 4. --disable --json -> PUT triggers_enabled=false and emit JSON.
	triggerJiraSettingsEnable = false
	triggerJiraSettingsDisable = true
	outputJSONFlag = true
	stdout = captureStdout(t, func() {
		err = runTriggerJiraSettings(triggerJiraSettingsCmd, nil)
	})
	require.NoError(t, err)
	require.Len(t, putBodies, 2)
	require.NotNil(t, putBodies[1].TriggersEnabled)
	assert.False(t, *putBodies[1].TriggersEnabled)
	var decoded hubclient.ProjectJiraTriggerSettings
	require.NoError(t, json.Unmarshal([]byte(stdout), &decoded))
	assert.False(t, decoded.TriggersEnabled)
	assert.True(t, decoded.Linked)
}

func TestTriggerJira_CommandGates(t *testing.T) {
	// Agent mode: trigger.jira must remain excluded (human-mode only).
	assert.False(t, agentAllowed["trigger.jira"])
	assert.False(t, agentAllowed["trigger.jira.status"])
	assert.False(t, agentAllowed["trigger.jira.settings"])

	// Windows gate: client-only hub API commands are explicitly allowed.
	assert.True(t, windowsAllowed["trigger.jira"])
	assert.True(t, windowsAllowed["trigger.jira.status"])
	assert.True(t, windowsAllowed["trigger.jira.settings"])
}
