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

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLogsHasNoFollowFlag checks that --follow is gone: it only ever worked
// for local agents, which were removed with local mode.
func TestLogsHasNoFollowFlag(t *testing.T) {
	assert.Nil(t, logsCmd.Flags().Lookup("follow"))
	assert.Nil(t, logsCmd.Flags().ShorthandLookup("f"))
}

// TestGetHubLogs_ConcealedPeerFallsThroughToLogsRefusal checks that when
// single-agent GET returns 404 (as getProjectAgent does for an unrelated peer
// when called from an agent), getHubLogs still calls the logs endpoint so the
// hub's 403 refusal pointing to 'scion look' reaches the caller.
func TestGetHubLogs_ConcealedPeerFallsThroughToLogsRefusal(t *testing.T) {
	const refusalMsg = "Agents can only read logs of agents they are responsible for; use 'scion look' to inspect other agents"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/agents/peer":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "Resource not found"},
			})
		case "/api/v1/projects/proj-1/agents/peer/logs":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "forbidden", "message": refusalMsg},
			})
		case "/api/v1/projects/proj-1/agents/missing", "/api/v1/projects/proj-1/agents/missing/logs":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "Agent not found"},
			})
		case "/api/v1/projects/proj-1/agents/child":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "child-id", "name": "child", "runtime": "docker"})
		case "/api/v1/projects/proj-1/agents/child/logs":
			_ = json.NewEncoder(w).Encode(map[string]any{"logs": "child log line\n"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{
		Client:    client,
		Endpoint:  srv.URL,
		ProjectID: "proj-1",
	}

	t.Run("concealed peer surfaces logs 403 refusal", func(t *testing.T) {
		err := getHubLogs(context.Background(), hubCtx, "peer")
		require.Error(t, err)
		assert.Contains(t, err.Error(), refusalMsg)
	})

	t.Run("missing agent still returns 404", func(t *testing.T) {
		err := getHubLogs(context.Background(), hubCtx, "missing")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Agent not found")
	})

	t.Run("descendant agent succeeds", func(t *testing.T) {
		err := getHubLogs(context.Background(), hubCtx, "child")
		require.NoError(t, err)
	})
}
