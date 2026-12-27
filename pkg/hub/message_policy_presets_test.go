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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/messagepolicypresets"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMessagePolicyPresets_AnyTokenReads pins the admit_self bearer
// disposition, experiment gating (404 when hub.message_policies is off), and
// agent-token access on GET /api/v1/message-policy-presets through the full
// Hub Server auth middleware.
func TestMessagePolicyPresets_AnyTokenReads(t *testing.T) {
	srv, s, user, project := setupCredentialTestServer(t)

	// Experiment off by default -> 404.
	for _, key := range authenticatedReadTokens(t, srv, s, "ar-mp-presets-off") {
		rec := doRequestWithToken(t, srv, key, http.MethodGet, "/api/v1/message-policy-presets", nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		break
	}

	// Enable hub.message_policies.
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, true)

	for _, key := range authenticatedReadTokens(t, srv, s, "ar-mp-presets-on") {
		rec := doRequestWithToken(t, srv, key, http.MethodGet, "/api/v1/message-policy-presets", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp messagepolicypresets.ListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotEmpty(t, resp.Presets)
		assert.Equal(t, messagepolicy.PresetIDUseDecisionsForChoices, resp.Presets[0].ID)
	}

	// Agent token principal also reads presets.
	agentID := tid("ar-mp-presets-agent")
	createCredTestAgent(t, s, agentID, project.ID, user.ID)
	agentTok, err := srv.GenerateAgentToken(agentID, project.ID, nil, AgentRoleBaseline, nil)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/message-policy-presets", nil)
	req.Header.Set("X-Scion-Agent-Token", agentTok)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp messagepolicypresets.ListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Presets)
	assert.Equal(t, messagepolicy.PresetIDUseDecisionsForChoices, resp.Presets[0].ID)

	// Unsupported method -> 405.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/message-policy-presets", nil)
	req.Header.Set("X-Scion-Agent-Token", agentTok)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
}
