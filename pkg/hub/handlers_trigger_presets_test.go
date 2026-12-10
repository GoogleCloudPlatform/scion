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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTriggerPresets_AnyTokenReadsAndCompiles pins the admit_self bearer
// disposition and agent-token access on GET /api/v1/trigger-presets and
// POST /api/v1/trigger-presets/compile through the full Hub Server auth
// middleware.
func TestTriggerPresets_AnyTokenReadsAndCompiles(t *testing.T) {
	srv, s, user, project := setupCredentialTestServer(t)
	setGitHubTriggersExperimentForRouting(t, srv, true)

	compileBody := map[string]any{
		"preset": "github.pr_opened",
	}

	for _, key := range authenticatedReadTokens(t, srv, s, "ar-trigger-presets") {
		rec := doRequestWithToken(t, srv, key, http.MethodGet, "/api/v1/trigger-presets?source=github", nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = doRequestWithToken(t, srv, key, http.MethodPost, "/api/v1/trigger-presets/compile", compileBody)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	// Agent token principal also reads and compiles presets.
	agentID := tid("ar-presets-agent")
	createCredTestAgent(t, s, agentID, project.ID, user.ID)
	agentTok, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/trigger-presets?source=github", nil)
	req.Header.Set("X-Scion-Agent-Token", agentTok)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rawBody, err := json.Marshal(compileBody)
	require.NoError(t, err)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Agent-Token", agentTok)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
