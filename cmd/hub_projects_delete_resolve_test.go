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
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	deleteTestIDA = "0b9a4c1e-2f3d-4e5a-8b6c-7d8e9f0a1b2c"
	deleteTestIDB = "5f1e2d3c-4b5a-4987-8a6b-1c2d3e4f5a6b"
	// deleteTestIDC is the ID of a project whose name is another
	// project's ID (deleteTestIDA).
	deleteTestIDC = "7a6b5c4d-3e2f-4a1b-9c8d-0e1f2a3b4c5d"
	// deleteTestNamedUUID is a UUID-shaped name that is no project's ID.
	deleteTestNamedUUID = "2c3d4e5f-6a7b-4c8d-9e0f-1a2b3c4d5e6f"
	deleteTestIDD       = "3d4e5f6a-7b8c-4d9e-8f0a-2b3c4d5e6f7a"
)

// setupProjectsDeleteTest wires a fake hub for `scion hub projects delete`
// and resets the flags the command reads.
func setupProjectsDeleteTest(t *testing.T, confirm bool) *fakeProjectsHub {
	t.Helper()
	origHome := os.Getenv("HOME")
	origProjectPath := projectPath
	origFormat, origYes, origNonInteractive, origForce := outputFormat, autoConfirm, nonInteractive, hubProjectsDeleteForce
	t.Cleanup(func() {
		_ = os.Setenv("HOME", origHome)
		projectPath = origProjectPath
		outputFormat, autoConfirm, nonInteractive, hubProjectsDeleteForce = origFormat, origYes, origNonInteractive, origForce
	})

	hub := &fakeProjectsHub{projects: []hubclient.Project{
		{ID: deleteTestIDA, Name: "My Project", Slug: "my-project"},
		{ID: deleteTestIDB, Name: "tools", Slug: "tools"},
		{ID: deleteTestIDC, Name: deleteTestIDA, Slug: "decoy"},
		{ID: deleteTestIDD, Name: deleteTestNamedUUID, Slug: "named-uuid"},
	}}
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
	projectPath = setupEnvProject(t, tmpHome, srv.URL)

	outputFormat, autoConfirm, nonInteractive, hubProjectsDeleteForce = "", confirm, false, false
	return hub
}

// TestRunHubProjectsDelete_Resolve covers ptone/scion#3792: `scion hub
// projects delete` accepts a project UUID as well as a name, resolving it
// exactly as `scion hub projects info` does, and an unknown UUID never
// reaches the delete call.
func TestRunHubProjectsDelete_Resolve(t *testing.T) {
	tests := []struct {
		name       string
		arg        string
		wantDelete []string
		wantErr    string
		wantReqs   []string
	}{
		{
			// deleteTestIDA is also the name of another project
			// (deleteTestIDC). The ID match wins: the name lookup is never
			// made and the decoy is not touched.
			name:       "uuid deletes that project",
			arg:        deleteTestIDA,
			wantDelete: []string{deleteTestIDA},
			wantReqs: []string{
				"/api/v1/projects/" + deleteTestIDA,
				"/api/v1/projects/" + deleteTestIDA + "/providers",
				"/api/v1/projects/" + deleteTestIDA,
			},
		},
		{
			name:       "name deletes via name lookup only",
			arg:        "My Project",
			wantDelete: []string{deleteTestIDA},
			wantReqs: []string{
				"/api/v1/projects?name=My+Project",
				"/api/v1/projects/" + deleteTestIDA + "/providers",
				"/api/v1/projects/" + deleteTestIDA,
			},
		},
		{
			name:       "slug equal to name deletes as before",
			arg:        "tools",
			wantDelete: []string{deleteTestIDB},
			wantReqs: []string{
				"/api/v1/projects?name=tools",
				"/api/v1/projects/" + deleteTestIDB + "/providers",
				"/api/v1/projects/" + deleteTestIDB,
			},
		},
		{
			name:    "unknown uuid reports not found and deletes nothing",
			arg:     "9d8c7b6a-5f4e-4d3c-9b2a-1f0e9d8c7b6a",
			wantErr: "project '9d8c7b6a-5f4e-4d3c-9b2a-1f0e9d8c7b6a' not found",
		},
		{
			name:    "unknown name reports not found and deletes nothing",
			arg:     "missing",
			wantErr: "project 'missing' not found",
		},
		{
			// Same as `hub projects info` and as delete before the change:
			// a UUID-shaped string that is no project's ID still matches a
			// project whose name is exactly that string.
			name:       "uuid-shaped name with no ID match resolves like info",
			arg:        deleteTestNamedUUID,
			wantDelete: []string{deleteTestIDD},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := setupProjectsDeleteTest(t, true)

			err := runHubProjectsDelete(hubProjectsDeleteCmd, []string{tt.arg})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, tt.wantErr, err.Error())
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantDelete, hub.deletes, "delete calls")
			if tt.wantReqs != nil {
				assert.Equal(t, tt.wantReqs, hub.recorded())
			}

			// Delete picks the same project that info shows.
			if tt.wantErr == "" {
				client, cerr := hubclient.New(os.Getenv("SCION_HUB_ENDPOINT"))
				require.NoError(t, cerr)
				got, rerr := resolveProjectNameOrID(t.Context(), client, tt.arg, false)
				require.NoError(t, rerr)
				assert.Equal(t, tt.wantDelete, []string{got.ID})
			}
		})
	}
}

// TestRunHubProjectsDelete_ConfirmationUnchanged checks a project given by
// UUID still goes through the confirmation prompt: declining deletes
// nothing, accepting deletes the project.
func TestRunHubProjectsDelete_ConfirmationUnchanged(t *testing.T) {
	t.Run("declined", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, false)
		withStdin(t, "n\n")

		err := runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDB})
		require.Error(t, err)
		assert.Equal(t, "deletion cancelled", err.Error())
		assert.Empty(t, hub.deletes)
	})

	// Without a terminal the prompt is not read, so acceptance is given the
	// non-interactive way, with --yes.
	t.Run("accepted", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, true)

		require.NoError(t, runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA}))
		assert.Equal(t, []string{deleteTestIDA}, hub.deletes)
	})

	// A piped "y" without a terminal is not an answer: the prompt answers No.
	t.Run("piped yes without terminal is declined", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, false)
		withStdin(t, "y\n")

		err := runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA})
		require.Error(t, err)
		assert.Equal(t, "deletion cancelled", err.Error())
		assert.Empty(t, hub.deletes)
	})
}

// TestHubProjectsDeleteHelpMentionsID checks the usage and help text
// advertise project ID lookup.
func TestHubProjectsDeleteHelpMentionsID(t *testing.T) {
	assert.Contains(t, hubProjectsDeleteCmd.Use, "project-name-or-id")
	assert.Contains(t, hubProjectsDeleteCmd.Long, "project ID (UUID)")
}

// TestRunHubProjectsInfoDelete_EmptyArg checks that an empty or
// whitespace-only project argument is rejected before any hub request, so
// neither `hub projects info ""` nor `hub projects delete ""` falls through
// to an unfiltered project list (which could match a single project).
func TestRunHubProjectsInfoDelete_EmptyArg(t *testing.T) {
	const wantErr = "project name or ID must not be empty"
	for _, arg := range []string{"", "   ", "\t"} {
		t.Run("info "+strconv.Quote(arg), func(t *testing.T) {
			hub := setupProjectsDeleteTest(t, true)
			err := runHubProjectsInfo(hubProjectsInfoCmd, []string{arg})
			require.Error(t, err)
			assert.Equal(t, wantErr, err.Error())
			assert.Empty(t, hub.recorded(), "hub requests")
		})
		t.Run("delete "+strconv.Quote(arg), func(t *testing.T) {
			hub := setupProjectsDeleteTest(t, true)
			err := runHubProjectsDelete(hubProjectsDeleteCmd, []string{arg})
			require.Error(t, err)
			assert.Equal(t, wantErr, err.Error())
			assert.Empty(t, hub.recorded(), "hub requests")
			assert.Empty(t, hub.deletes, "delete calls")
		})
	}
}

// TestRunHubProjectsDelete_AgentsRemain covers ptone/scion#4811: without
// --force the hub's 409 refusal is printed with the remaining agents and
// the --force hint; with --force the delete is sent with force=true.
func TestRunHubProjectsDelete_AgentsRemain(t *testing.T) {
	t.Run("refused without force", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, true)
		hub.agentsRemain = true

		err := runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "worker (a-1), delete failed")
		assert.Contains(t, err.Error(), "... and more")
		assert.Contains(t, err.Error(), "--force")
		assert.Empty(t, hub.deletes)
	})

	t.Run("refused without force, JSON output", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, true)
		hub.agentsRemain = true
		outputFormat = "json"

		var err error
		out := captureStdout(t, func() {
			err = runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA})
		})
		require.Error(t, err)
		assert.True(t, isReportedInJSON(err), "the refusal is reported in the JSON document")
		var got ActionResult
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		assert.Equal(t, "error", got.Status)
		assert.Equal(t, deleteTestIDA, got.Details["projectId"])
		assert.Equal(t, true, got.Details["truncated"])
		agents, ok := got.Details["agents"].([]interface{})
		require.True(t, ok, "details.agents is a list: %v", got.Details)
		require.Len(t, agents, 1)
		agent, _ := agents[0].(map[string]interface{})
		assert.Equal(t, "a-1", agent["id"])
		assert.Equal(t, "worker", agent["slug"])
		assert.Equal(t, "failed", agent["deletionState"])
		assert.Empty(t, hub.deletes)
	})

	t.Run("force deletes", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, true)
		hub.agentsRemain = true
		hubProjectsDeleteForce = true

		require.NoError(t, runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA}))
		assert.Equal(t, []string{deleteTestIDA}, hub.deletes)
		reqs := hub.recorded()
		require.NotEmpty(t, reqs)
		assert.Equal(t, "/api/v1/projects/"+deleteTestIDA+"?force=true", reqs[len(reqs)-1])
	})
}

// TestRunHubProjectsDelete_PlacementRefusal covers ptone/scion#5646: when the
// Hub's 409 project-delete refusal flags agents with placementRefusal and
// includes placementDocsUrl, `scion hub projects delete` surfaces the
// per-agent placement flag and documentation link in both text and JSON
// output.
func TestRunHubProjectsDelete_PlacementRefusal(t *testing.T) {
	const docsURL = "https://googlecloudplatform.github.io/scion/hosted/ha/multi-broker/#inconsistent-agent-placement"
	const body = `{"error":{"code":"conflict","message":"cannot delete","details":{` +
		`"agents":[` +
		`{"id":"a-1","slug":"healthy"},` +
		`{"id":"a-2","slug":"stale","placementRefusal":"runtime_target_pin_stale"},` +
		`{"id":"a-3","slug":"broken","deletionState":"failed","placementRefusal":"runtime_broker_missing"}` +
		`],` +
		`"truncated":false,` +
		`"placementDocsUrl":"` + docsURL + `"` +
		`}}}`

	t.Run("text output shows per-agent placement flag and docs link", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, true)
		hub.agentsRemain = true
		hub.agentsRemainBody = body

		err := runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA})
		require.Error(t, err)
		msg := err.Error()
		assert.Contains(t, msg, "\n  - healthy (a-1)\n")
		assert.Contains(t, msg, "\n  - stale (a-2), inconsistent placement (runtime_target_pin_stale)\n")
		assert.Contains(t, msg, "\n  - broken (a-3), delete failed, inconsistent placement (runtime_broker_missing)\n")
		assert.Contains(t, msg, "cannot be deleted individually; see "+docsURL)
		assert.Contains(t, msg, "--force")
		assert.Empty(t, hub.deletes)
	})

	t.Run("JSON output preserves placementRefusal and placementDocsUrl", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, true)
		hub.agentsRemain = true
		hub.agentsRemainBody = body
		outputFormat = "json"

		var err error
		out := captureStdout(t, func() {
			err = runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA})
		})
		require.Error(t, err)
		assert.True(t, isReportedInJSON(err))

		var got ActionResult
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		assert.Equal(t, "error", got.Status)
		assert.Equal(t, docsURL, got.Details["placementDocsUrl"])
		assert.Contains(t, got.Message, "inconsistent placement (runtime_target_pin_stale)")
		assert.Contains(t, got.Message, docsURL)

		agents, ok := got.Details["agents"].([]interface{})
		require.True(t, ok)
		require.Len(t, agents, 3)
		agent0, _ := agents[0].(map[string]interface{})
		agent1, _ := agents[1].(map[string]interface{})
		agent2, _ := agents[2].(map[string]interface{})
		assert.NotContains(t, agent0, "placementRefusal")
		assert.Equal(t, "runtime_target_pin_stale", agent1["placementRefusal"])
		assert.Equal(t, "runtime_broker_missing", agent2["placementRefusal"])
		assert.Empty(t, hub.deletes)
	})
}

func TestProjectHasAgentsMessage(t *testing.T) {
	const docsURL = "https://googlecloudplatform.github.io/scion/hosted/ha/multi-broker/#inconsistent-agent-placement"

	t.Run("no placement refusal omits placement guidance", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusConflict,
			Details: map[string]interface{}{
				"agents": []interface{}{
					map[string]interface{}{"id": "a-1", "slug": "worker"},
				},
				"truncated": false,
			},
		}
		msg, _, ok := projectHasAgentsMessage(apiErr)
		require.True(t, ok)
		assert.Contains(t, msg, "\n  - worker (a-1)\n")
		assert.NotContains(t, msg, "inconsistent placement")
		assert.NotContains(t, msg, "cannot be deleted individually")
	})

	t.Run("placement refusal without docs URL still explains refusal", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusConflict,
			Details: map[string]interface{}{
				"agents": []interface{}{
					map[string]interface{}{
						"id":               "a-2",
						"slug":             "stuck",
						"placementRefusal": "runtime_target_mismatch",
					},
				},
			},
		}
		msg, _, ok := projectHasAgentsMessage(apiErr)
		require.True(t, ok)
		assert.Contains(t, msg, "stuck (a-2), inconsistent placement (runtime_target_mismatch)")
		assert.Contains(t, msg, "Agents with inconsistent saved placement cannot be deleted individually\n")
		assert.NotContains(t, msg, "; see ")
	})

	t.Run("placement refusal with docs URL includes both", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusConflict,
			Details: map[string]interface{}{
				"agents": []interface{}{
					map[string]interface{}{
						"id":               "a-2",
						"slug":             "stuck",
						"placementRefusal": "runtime_target_pin_stale",
					},
				},
				"placementDocsUrl": docsURL,
			},
		}
		msg, _, ok := projectHasAgentsMessage(apiErr)
		require.True(t, ok)
		assert.Contains(t, msg, "stuck (a-2), inconsistent placement (runtime_target_pin_stale)")
		assert.Contains(t, msg, "Agents with inconsistent saved placement cannot be deleted individually; see "+docsURL+"\n")
	})
}

// TestRunHubProjectsDelete_StorageKept200Succeeds verifies `scion hub projects
// delete` succeeds cleanly in both human and JSON output modes when the Hub
// answers 200 OK with storageKept (ptone/scion#4474).
func TestRunHubProjectsDelete_StorageKept200Succeeds(t *testing.T) {
	kept := []hubclient.StorageKeptItem{{
		Code:    "runtime-broker-project-directory",
		Message: "One or more Runtime Brokers kept their local project directory.",
	}}

	t.Run("text", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, true)
		hub.storageKept = kept

		out := captureStdout(t, func() {
			require.NoError(t, runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA}))
		})
		assert.Equal(t, []string{deleteTestIDA}, hub.deletes)
		assert.Contains(t, out, "Project 'My Project' deleted successfully.")
	})

	t.Run("json", func(t *testing.T) {
		hub := setupProjectsDeleteTest(t, true)
		hub.storageKept = kept
		outputFormat = "json"

		out := captureStdout(t, func() {
			require.NoError(t, runHubProjectsDelete(hubProjectsDeleteCmd, []string{deleteTestIDA}))
		})
		var got ActionResult
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		assert.Equal(t, "success", got.Status)
		assert.Equal(t, deleteTestIDA, got.Details["projectId"])
	})
}
