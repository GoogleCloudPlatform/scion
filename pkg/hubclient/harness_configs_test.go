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

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHarnessConfigService_GetAndList_DecodeCapabilities(t *testing.T) {
	const hcJSON = `{
		"id": "hc-codex-1",
		"name": "codex",
		"slug": "codex",
		"harness": "codex",
		"scope": "global",
		"status": "active",
		"config": {
			"harness": "codex",
			"image": "scion-codex:latest",
			"capabilities": {
				"harness": "codex",
				"limits": {
					"max_turns": {"support": "yes"},
					"max_model_calls": {"support": "no", "reason": "no model events"},
					"max_duration": {"support": "yes"}
				},
				"resume": {"support": "yes"},
				"agent_plugins": {"support": "partial", "reason": "Native install via local marketplace"}
			}
		}
	}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/harness-configs/hc-codex-1":
			_, _ = w.Write([]byte(hcJSON))
		case "/api/v1/harness-configs":
			_, _ = w.Write([]byte(`{"harnessConfigs":[` + hcJSON + `],"totalCount":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	got, err := c.HarnessConfigs().Get(context.Background(), "hc-codex-1")
	require.NoError(t, err)
	require.NotNil(t, got.Config)
	require.NotNil(t, got.Config.Capabilities)
	assert.Equal(t, "codex", got.Config.Capabilities.Harness)
	assert.Equal(t, api.SupportYes, got.Config.Capabilities.Limits.MaxTurns.Support)
	assert.Equal(t, api.CapabilityField{Support: api.SupportNo, Reason: "no model events"}, got.Config.Capabilities.Limits.MaxModelCalls)
	assert.Equal(t, api.SupportYes, got.Config.Capabilities.Resume.Support)
	assert.Equal(t, api.CapabilityField{
		Support: api.SupportPartial,
		Reason:  "Native install via local marketplace",
	}, got.Config.Capabilities.AgentPlugins)

	listResp, err := c.HarnessConfigs().List(context.Background(), &ListHarnessConfigsOptions{Status: "active"})
	require.NoError(t, err)
	require.Len(t, listResp.HarnessConfigs, 1)
	require.NotNil(t, listResp.HarnessConfigs[0].Config)
	require.NotNil(t, listResp.HarnessConfigs[0].Config.Capabilities)
	assert.Equal(t, got.Config.Capabilities, listResp.HarnessConfigs[0].Config.Capabilities)
}

func TestHarnessConfigService_GetAndList_DecodeSourceCommit(t *testing.T) {
	const wantCommit = "0123456789abcdef0123456789abcdef01234567"
	const hcJSON = `{
		"id": "hc-src-1",
		"name": "claude",
		"slug": "claude",
		"harness": "claude",
		"scope": "global",
		"status": "active",
		"sourceUrl": "https://github.com/acme/repo/tree/main/.scion/harness-configs/claude",
		"sourceCommit": "` + wantCommit + `"
	}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/harness-configs/hc-src-1":
			_, _ = w.Write([]byte(hcJSON))
		case "/api/v1/harness-configs":
			_, _ = w.Write([]byte(`{"harnessConfigs":[` + hcJSON + `],"totalCount":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	got, err := c.HarnessConfigs().Get(context.Background(), "hc-src-1")
	require.NoError(t, err)
	assert.Equal(t, wantCommit, got.SourceCommit)

	listResp, err := c.HarnessConfigs().List(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, listResp.HarnessConfigs, 1)
	assert.Equal(t, wantCommit, listResp.HarnessConfigs[0].SourceCommit)
}

func TestHarnessConfigService_WithHarnessConfigAgentID(t *testing.T) {
	var gotQueries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQueries = append(gotQueries, r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/harness-configs/hc-1":
			_ = json.NewEncoder(w).Encode(HarnessConfig{ID: "hc-1", Name: "user-hc"})
		case "/api/v1/harness-configs/hc-1/download":
			_ = json.NewEncoder(w).Encode(DownloadResponse{Files: []DownloadURLInfo{{Path: "config.yaml", URL: "https://example.invalid/f"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := New(server.URL)
	require.NoError(t, err)

	ctxWithAgent := WithHarnessConfigAgentID(context.Background(), "agent-uuid-123")
	_, err = client.HarnessConfigs().Get(ctxWithAgent, "hc-1")
	require.NoError(t, err)
	_, err = client.HarnessConfigs().RequestDownloadURLs(ctxWithAgent, "hc-1")
	require.NoError(t, err)
	_, err = client.HarnessConfigs().Get(context.Background(), "hc-1")
	require.NoError(t, err)
	_, err = client.HarnessConfigs().RequestDownloadURLs(WithHarnessConfigAgentID(context.Background(), ""), "hc-1")
	require.NoError(t, err)

	want := []string{
		"/api/v1/harness-configs/hc-1?agentId=agent-uuid-123",
		"/api/v1/harness-configs/hc-1/download?agentId=agent-uuid-123",
		"/api/v1/harness-configs/hc-1?",
		"/api/v1/harness-configs/hc-1/download?",
	}
	assert.Equal(t, want, gotQueries)
}
