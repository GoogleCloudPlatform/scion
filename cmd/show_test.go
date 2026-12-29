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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShowAgentViaHub_TextOutput_Full(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")
	clitime.SetZone(time.UTC)
	defer clitime.SetZone(time.Local)

	created := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	updated := time.Date(2026, 11, 20, 10, 5, 0, 0, time.UTC)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/agents/claude-dev":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                "agent-uuid-1",
				"slug":              "claude-dev",
				"name":              "Claude Dev",
				"projectId":         "proj-1",
				"project":           "my-project",
				"phase":             "running",
				"activity":          "thinking",
				"containerStatus":   "Up 10 minutes",
				"template":          "developer",
				"harnessConfig":     "claude-default",
				"resolvedHarness":   "claude",
				"generation":        2,
				"runtime":           "docker",
				"runtimeState":      "running",
				"runtimeBrokerId":   "broker-1",
				"runtimeBrokerName": "local-broker",
				"taskSummary":       "Implement scion show",
				"created":           created,
				"updated":           updated,
				"labels": map[string]string{
					"team": "core",
					"env":  "staging",
				},
				"appliedConfig": map[string]any{
					"model":   "claude-sonnet",
					"image":   "scion/claude:latest",
					"profile": "dev-profile",
					"gcpIdentity": map[string]any{
						"metadataMode":        "assign",
						"serviceAccountId":    "sa-1",
						"serviceAccountEmail": "bot@proj.iam.gserviceaccount.com",
					},
				},
				"authority": map[string]any{
					"state": "live",
				},
				"harnessCapabilities": map[string]any{
					"harness": "claude",
					"resume": map[string]any{
						"support": "yes",
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/gcp-service-accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"id":          "sa-1",
						"email":       "bot@proj.iam.gserviceaccount.com",
						"displayName": "Deploy Bot",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-1"}

	var out bytes.Buffer
	require.NoError(t, showAgentViaHub(context.Background(), &out, hubCtx, "claude-dev", false))

	got := out.String()
	assert.Contains(t, got, "Agent:")
	assert.Contains(t, got, "claude-dev")
	assert.Contains(t, got, "ID:")
	assert.Contains(t, got, "agent-uuid-1")
	assert.Contains(t, got, "Project:")
	assert.Contains(t, got, "my-project")
	assert.Contains(t, got, "Phase:")
	assert.Contains(t, got, "running")
	assert.Contains(t, got, "Activity:")
	assert.Contains(t, got, "thinking")
	assert.Contains(t, got, "Container:")
	assert.Contains(t, got, "Up 10 minutes")
	assert.Contains(t, got, "Template:")
	assert.Contains(t, got, "developer")
	assert.Contains(t, got, "Harness Config:")
	assert.Contains(t, got, "claude-default")
	assert.Contains(t, got, "Harness:")
	assert.Contains(t, got, "claude")
	assert.Contains(t, got, "Resume:")
	assert.Regexp(t, `Resume:\s+yes\n`, got)
	assert.Contains(t, got, "Model:")
	assert.Contains(t, got, "claude-sonnet")
	assert.Contains(t, got, "Image:")
	assert.Contains(t, got, "scion/claude:latest")
	assert.Contains(t, got, "Generation:")
	assert.Contains(t, got, "2")
	assert.Contains(t, got, "Broker:")
	assert.Contains(t, got, "local-broker (broker-1)")
	assert.Contains(t, got, "Runtime:")
	assert.Contains(t, got, "docker")
	assert.Contains(t, got, "Profile:")
	assert.Contains(t, got, "dev-profile")
	assert.Contains(t, got, "Authority:")
	assert.Regexp(t, `Authority:\s+live\n`, got)
	assert.Contains(t, got, "GCP Identity:")
	assert.Contains(t, got, `assign as "Deploy Bot"`)
	assert.Contains(t, got, "Labels:")
	assert.Contains(t, got, "env=staging,team=core")
	assert.Contains(t, got, "Task:")
	assert.Contains(t, got, "Implement scion show")
	assert.Contains(t, got, "Created:")
	assert.Contains(t, got, "2026-11-20 10:00:00 UTC")
}

func TestShowAgentViaHub_TextOutput_ResumeNoWithReason(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects/proj-1/agents/shell-runner" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "agent-uuid-2",
				"slug":            "shell-runner",
				"projectId":       "proj-1",
				"phase":           "running",
				"template":        "shell",
				"resolvedHarness": "generic",
				"harnessCapabilities": map[string]any{
					"harness": "generic",
					"resume": map[string]any{
						"support": "no",
						"reason":  "Generic harness does not support session resume",
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-1"}

	var out bytes.Buffer
	require.NoError(t, showAgentViaHub(context.Background(), &out, hubCtx, "shell-runner", false))

	got := out.String()
	assert.Regexp(t, `Harness:\s+generic\n`, got)
	assert.Regexp(t, `Resume:\s+no \(Generic harness does not support session resume\)\n`, got)
	assert.Regexp(t, `GCP Identity:\s+none\n`, got)
	assert.Regexp(t, `Labels:\s+\(none\)\n`, got)
}

func TestPrintAgentShowText_ReasonsAndEdgeCases(t *testing.T) {
	exitCode137 := 137

	tests := []struct {
		name          string
		info          api.AgentInfo
		showAuthority bool
		wantContains  []string
		wantAbsent    []string
	}{
		{
			name: "halted with exit reason and exit code",
			info: api.AgentInfo{
				Slug:       "worker-1",
				Phase:      "halted",
				ExitReason: "preempted",
				ExitCode:   &exitCode137,
			},
			wantContains: []string{
				"halted (preempted)",
				"Exit Code:",
				"137",
				"unknown", // resume unknown when capabilities nil
			},
		},
		{
			name: "suspended with reason and never policy",
			info: api.AgentInfo{
				Slug:          "worker-2",
				Phase:         "suspended",
				SuspendReason: "idle",
				SuspendPolicy: "never",
			},
			wantContains: []string{
				"suspended (idle)",
				"Suspend Policy:",
				"never",
			},
		},
		{
			name: "stalled activity shows prior activity and message",
			info: api.AgentInfo{
				Slug:                "worker-3",
				Phase:               "running",
				Activity:            "stalled",
				StalledFromActivity: "executing",
				Detail:              &api.AgentDetail{Message: "no hook activity"},
			},
			wantContains: []string{
				"stalled (was executing)",
				"Message:",
				"no hook activity",
			},
		},
		{
			name: "stalled session_start_timeout shows clearer subtitle",
			info: api.AgentInfo{
				Slug:                "worker-3b",
				Phase:               "running",
				Activity:            "stalled",
				StalledFromActivity: "initializing",
				StallReason:         "session_start_timeout",
			},
			wantContains: []string{
				"stalled (harness did not start session — check auth/logs)",
			},
		},
		{
			name: "provisioned only shows created (not started)",
			info: api.AgentInfo{
				Slug:            "worker-4",
				Phase:           "created",
				ProvisionedOnly: true,
			},
			wantContains: []string{
				"created (not started)",
			},
		},
		{
			name: "deletion hold shows state code and error",
			info: api.AgentInfo{
				Slug:          "worker-5",
				Phase:         "stopped",
				DeletionState: "held",
				DeletionCode:  "capture_pending",
				DeletionError: "waiting for trajectory upload",
			},
			wantContains: []string{
				"Deletion:",
				"held (capture_pending): waiting for trajectory upload",
			},
		},
		{
			name: "orphaned authority shows cause and principal in human mode",
			info: api.AgentInfo{
				Slug:  "worker-6",
				Phase: "running",
				Authority: &api.AgentAuthority{
					State: api.AgentAuthorityOrphaned,
					Cause: api.AgentAuthorityCauseDelegatorDeleted,
					Principal: &api.AgentAuthorityPrincipal{
						Kind:    "user",
						ID:      "u-42",
						Deleted: true,
					},
				},
			},
			showAuthority: true,
			wantContains: []string{
				"Authority:",
				"orphaned (delegator_deleted, user u-42 deleted)",
			},
		},
		{
			name: "unknown authority cause is sanitized",
			info: api.AgentInfo{
				Slug:  "worker-7",
				Phase: "running",
				Authority: &api.AgentAuthority{
					State: api.AgentAuthorityRevoked,
					Cause: "untrusted\x1b[31m-cause",
				},
			},
			showAuthority: true,
			wantContains: []string{
				"revoked (unknown)",
			},
			wantAbsent: []string{
				"untrusted",
			},
		},
		{
			name: "authority hidden when showAuthority is false",
			info: api.AgentInfo{
				Slug:  "worker-8",
				Phase: "running",
				Authority: &api.AgentAuthority{
					State: api.AgentAuthorityOrphaned,
					Cause: api.AgentAuthorityCauseDelegatorDeleted,
				},
			},
			showAuthority: false,
			wantAbsent: []string{
				"Authority:",
				"orphaned",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, printAgentShowText(&buf, tc.info, tc.showAuthority))
			got := buf.String()
			for _, want := range tc.wantContains {
				assert.Contains(t, got, want)
			}
			for _, absent := range tc.wantAbsent {
				assert.NotContains(t, got, absent)
			}
		})
	}
}

func TestShowAgentViaHub_JSONOutput(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "human")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/agents/claude-dev":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "agent-uuid-1",
				"slug":            "claude-dev",
				"projectId":       "proj-1",
				"phase":           "running",
				"activity":        "executing",
				"template":        "developer",
				"resolvedHarness": "claude",
				"runtime":         "docker",
				"runtimeBrokerId": "broker-1",
				"labels":          map[string]string{"env": "prod"},
				"authority":       map[string]any{"state": "live"},
				"appliedConfig": map[string]any{
					"model":             "claude-opus-4-6",
					"templateHash":      "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"harnessConfigHash": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
					"gcpIdentity": map[string]any{
						"metadataMode":        "assign",
						"serviceAccountId":    "sa-1",
						"serviceAccountEmail": "bot@proj.iam.gserviceaccount.com",
					},
				},
				"harnessCapabilities": map[string]any{
					"harness": "claude",
					"resume":  map[string]any{"support": "yes"},
				},
			})
		case "/api/v1/runtime-brokers/broker-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "broker-1",
				"name": "enriched-broker",
			})
		case "/api/v1/projects/proj-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "proj-1",
				"name": "enriched-project",
			})
		case "/api/v1/gcp-service-accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"id": "sa-1", "displayName": "Prod Bot"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-1"}

	var out bytes.Buffer
	require.NoError(t, showAgentViaHub(context.Background(), &out, hubCtx, "claude-dev", true))

	var got api.AgentInfo
	require.NoError(t, json.Unmarshal(out.Bytes(), &got), out.String())

	assert.Equal(t, "agent-uuid-1", got.ID)
	assert.Equal(t, "claude-dev", got.Slug)
	assert.Equal(t, "enriched-project", got.Project)
	assert.Equal(t, "enriched-broker", got.RuntimeBrokerName)
	assert.Equal(t, "running", got.Phase)
	assert.Equal(t, "executing", got.Activity)
	assert.Equal(t, "developer", got.Template)
	assert.Equal(t, "claude-opus-4-6", got.Model)
	assert.Equal(t, "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", got.TemplateContentHash)
	assert.Equal(t, "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", got.HarnessConfigContentHash)
	assert.Empty(t, got.TemplateHash)
	assert.Equal(t, "claude", got.ResolvedHarness)
	require.NotNil(t, got.HarnessCapabilities)
	assert.Equal(t, api.SupportYes, got.HarnessCapabilities.Resume.Support)
	require.NotNil(t, got.Authority)
	assert.Equal(t, api.AgentAuthorityLive, got.Authority.State)
	require.NotNil(t, got.GCPIdentity)
	assert.Equal(t, "assign", got.GCPIdentity.Mode)
	assert.Equal(t, "Prod Bot", got.GCPIdentity.DisplayName)
	assert.Equal(t, map[string]string{"env": "prod"}, got.Labels)
}

func TestShowAgentViaHub_AgentModeOmitsAuthority(t *testing.T) {
	t.Setenv("SCION_CLI_MODE", "agent")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects/proj-1/agents/worker-1" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        "agent-uuid-1",
				"slug":      "worker-1",
				"projectId": "proj-1",
				"phase":     "running",
				"authority": map[string]any{
					"state": "orphaned",
					"cause": "delegator_deleted",
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-1"}

	var textOut bytes.Buffer
	require.NoError(t, showAgentViaHub(context.Background(), &textOut, hubCtx, "worker-1", false))
	assert.NotContains(t, textOut.String(), "Authority:")

	var jsonOut bytes.Buffer
	require.NoError(t, showAgentViaHub(context.Background(), &jsonOut, hubCtx, "worker-1", true))
	assert.NotContains(t, jsonOut.String(), `"authority"`)
}

func TestShowAgentViaHub_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"code":    "not_found",
				"message": "agent not found",
			},
		})
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "proj-1"}

	var out bytes.Buffer
	err = showAgentViaHub(context.Background(), &out, hubCtx, "ghost-agent", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ghost-agent")
}

func TestShowCmd_GatesAndArgs(t *testing.T) {
	t.Run("agentAllowed includes show", func(t *testing.T) {
		assert.True(t, agentAllowed["show"], "show must be in agentAllowed")
		root, _ := gateTestTree(t)
		applyModeRestrictions(root, ModeAgent)
		found, _, err := root.Find([]string{"show"})
		require.NoError(t, err)
		assert.Equal(t, "show", found.Name())
	})

	t.Run("windowsAllowed includes show", func(t *testing.T) {
		assert.True(t, windowsAllowed["show"], "show must be in windowsAllowed")
		root, _ := gateTestTree(t)
		applyPlatformRestrictions(root, "windows")
		found, _, err := root.Find([]string{"show"})
		require.NoError(t, err)
		assert.Equal(t, "show", found.Name())
		assert.False(t, found.Hidden, "show must not be hidden on Windows")
		_, gated := found.Annotations[windowsGatedAnnotation]
		assert.False(t, gated, "show must not be gated on Windows")
	})

	t.Run("requires exactly one agent argument", func(t *testing.T) {
		assert.Error(t, showCmd.Args(showCmd, nil))
		assert.Error(t, showCmd.Args(showCmd, []string{"a", "b"}))
		assert.NoError(t, showCmd.Args(showCmd, []string{"my-agent"}))
	})

	t.Run("empty slugified name is usage error", func(t *testing.T) {
		err := runShow(showCmd, []string{"!!!"})
		require.Error(t, err)
		assert.True(t, isUsageError(err), "expected usage error, got: %v", err)
		assert.True(t, strings.Contains(err.Error(), "must not be empty"))
	})
}
