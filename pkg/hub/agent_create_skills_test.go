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
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateAgent_SkillsValidation_InvalidURIs(t *testing.T) {
	cases := []struct {
		name        string
		uri         string
		wantContain string
	}{
		{name: "file scheme", uri: "file:///tmp/my-skill", wantContain: "unsupported scheme"},
		{name: "arbitrary https URL", uri: "https://example.com/skill", wantContain: "unsupported scheme"},
		{name: "scion scheme", uri: "scion://foo", wantContain: "scion:// is not a supported scheme"},
		{name: "empty URI", uri: "   ", wantContain: "must not be empty"},
		{name: "malformed gcp-skill", uri: "gcp-skill://team/a/b", wantContain: "must not contain slashes"},
		{name: "gitlab when multi_provider off", uri: "gl://group/project/my-skill@main", wantContain: "unsupported scheme"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
			srv, s, project := setupCreateAgentServer(t, disp)
			setServerExperimentDefault(t, srv, experiments.SCMMultiProvider, false)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name:      "bad-skill-agent",
				ProjectID: project.ID,
				Config: &api.ScionConfig{
					Skills: []api.SkillReference{{URI: tc.uri}},
				},
			})

			require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())

			var errResp ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
			assert.Contains(t, errResp.Error.Message, tc.wantContain)

			fields, ok := errResp.Error.Details["fields"].(map[string]interface{})
			require.True(t, ok, "expected details.fields map, got: %#v", errResp.Error.Details)
			fieldMsg, ok := fields["skills[0]"].(string)
			require.True(t, ok, "expected skills[0] field error, got: %#v", fields)
			assert.Contains(t, fieldMsg, tc.wantContain)

			// Confirm no broken agent record was created.
			agents, err := s.ListAgents(context.Background(), store.AgentFilter{ProjectID: project.ID}, store.ListOptions{})
			require.NoError(t, err)
			assert.Empty(t, agents.Items, "no agent should be created when skill URI validation fails")
		})
	}
}

func TestCreateAgent_SkillsValidation_MultipleInvalidURIs(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s, project := setupCreateAgentServer(t, disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "multi-bad-skill-agent",
		ProjectID: project.ID,
		Config: &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "file:///tmp/one"},
				{URI: "my-skill"},
				{URI: "scion://bad"},
			},
		},
	})

	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)

	fields, ok := errResp.Error.Details["fields"].(map[string]interface{})
	require.True(t, ok)
	assert.Contains(t, fields, "skills[0]")
	assert.NotContains(t, fields, "skills[1]")
	assert.Contains(t, fields, "skills[2]")

	agents, err := s.ListAgents(context.Background(), store.AgentFilter{ProjectID: project.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, agents.Items)
}

func TestCreateAgent_SkillsValidation_NormalizesAndPersistsInCreateInputs(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s, project := setupCreateAgentServer(t, disp)
	ctx := context.Background()

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "valid-skills-agent",
		ProjectID: project.ID,
		Config: &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "  https://github.com/owner/repo/tree/main/skills/my-skill  "},
				{URI: "gcp-skill://team-skills/code-review@v1"},
				{URI: "skill://scion/global/alpha@^1.0"},
				{URI: "bare-skill"},
			},
		},
	})

	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var resp CreateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Agent)

	persisted, err := s.GetAgent(ctx, resp.Agent.ID)
	require.NoError(t, err)
	require.NotNil(t, persisted.AppliedConfig)
	require.NotNil(t, persisted.AppliedConfig.CreateInputs)
	require.NotNil(t, persisted.AppliedConfig.CreateInputs.InlineConfig)

	gotCreateURIs := make([]string, 0, len(persisted.AppliedConfig.CreateInputs.InlineConfig.Skills))
	for _, ref := range persisted.AppliedConfig.CreateInputs.InlineConfig.Skills {
		gotCreateURIs = append(gotCreateURIs, ref.URI)
	}
	assert.Equal(t, []string{
		"gh://owner/repo/my-skill@main",
		"gcp-skill://team-skills/code-review@v1",
		"skill://scion/global/alpha@^1.0",
		"bare-skill",
	}, gotCreateURIs)
}

func TestCreateAgent_SkillsValidation_MultiProviderEnabled(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s, project := setupCreateAgentServer(t, disp)
	setServerExperimentDefault(t, srv, experiments.SCMMultiProvider, true)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "gitlab-skill-agent",
		ProjectID: project.ID,
		Config: &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "gl://group/project/my-skill@main"},
			},
		},
	})

	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var resp CreateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Agent)

	persisted, err := s.GetAgent(context.Background(), resp.Agent.ID)
	require.NoError(t, err)
	require.NotNil(t, persisted.AppliedConfig.CreateInputs)
	require.NotNil(t, persisted.AppliedConfig.CreateInputs.InlineConfig)
	require.Len(t, persisted.AppliedConfig.CreateInputs.InlineConfig.Skills, 1)
	assert.Equal(t, "gl://group/project/my-skill@main", persisted.AppliedConfig.CreateInputs.InlineConfig.Skills[0].URI)
}
