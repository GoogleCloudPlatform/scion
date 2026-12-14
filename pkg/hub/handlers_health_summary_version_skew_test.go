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
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setAgentVersionSkewVisibilityExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.AgentVersionSkewVisibility {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func TestHandleHealthSummary_AgentVersionSkew_ExperimentAndCallerScope(t *testing.T) {
	origVer := version.Version
	version.Version = "v0.12.0"
	t.Cleanup(func() { version.Version = origVer })

	srv, s := testServer(t)
	tickHubInstance(t, srv)
	ctx := context.Background()

	alpha := &store.Project{ID: tid("hs-skew-alpha"), Name: "skew-alpha", Slug: "skew-alpha"}
	beta := &store.Project{ID: tid("hs-skew-beta"), Name: "skew-beta", Slug: "skew-beta"}
	require.NoError(t, s.CreateProject(ctx, alpha))
	require.NoError(t, s.CreateProject(ctx, beta))

	createSkewAgent := func(projID, slug, phase string, reported *store.AgentReportedRuntime) *store.Agent {
		ag := &store.Agent{
			ID:        tid("hs-skew-ag-" + slug),
			Slug:      slug,
			Name:      slug,
			ProjectID: projID,
			Phase:     phase,
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		if reported != nil {
			require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
				Phase:           phase,
				ReportedRuntime: reported,
			}))
		}
		return ag
	}

	agAlphaSkew := createSkewAgent(alpha.ID, "alpha-skew", string(state.PhaseRunning), &store.AgentReportedRuntime{
		ImageVersion:     "v0.11.0",
		SciontoolVersion: "v0.12.0",
	})
	agBetaSkew := createSkewAgent(beta.ID, "beta-skew", string(state.PhaseRunning), &store.AgentReportedRuntime{
		ImageVersion:     "v0.12.0",
		SciontoolVersion: "v0.11.5",
	})
	// Matching running agent and older image (nil reportedRuntime) must not be flagged.
	_ = createSkewAgent(alpha.ID, "alpha-match", string(state.PhaseRunning), &store.AgentReportedRuntime{
		ImageVersion:     "v0.12.0",
		SciontoolVersion: "v0.12.0",
	})
	_ = createSkewAgent(alpha.ID, "alpha-legacy", string(state.PhaseRunning), nil)

	alphaMember := healthSummaryRoleUser(t, s, "hs-skew-alpha-member", []string{"hub.health.read"})
	grantUserProjectAccess(t, s, alphaMember.ID, alpha.ID)

	t.Run("experiment enabled (default): admin sees both skewed agents and status stays healthy", func(t *testing.T) {
		rr := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		var resp HealthSummaryResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, HealthStatusHealthy, resp.Status)
		require.NotNil(t, resp.AgentVersionSkew)
		assert.Equal(t, 2, resp.AgentVersionSkew.Total)
		assert.False(t, resp.AgentVersionSkew.Truncated)
		require.Len(t, resp.AgentVersionSkew.Items, 2)

		var skewAttention []HealthAttentionItem
		var skewMessages []string
		for _, a := range resp.Attention {
			if a.Kind == HealthAttentionAgentImageSkew {
				skewAttention = append(skewAttention, a)
				skewMessages = append(skewMessages, a.Message)
				assert.Equal(t, HealthAttentionWarning, a.Severity)
			}
		}
		require.Len(t, skewAttention, 2)
		assert.ElementsMatch(t, []string{
			"Agent skew-alpha / alpha-skew runs image v0.11.0 (expected hub v0.12.0)",
			"Agent skew-beta / beta-skew runs sciontool v0.11.5 (expected hub v0.12.0)",
		}, skewMessages)
		assert.Equal(t, versionskew.ExpectedSourceHub, resp.AgentVersionSkew.Items[0].ExpectedSource)
	})

	t.Run("experiment enabled: caller scope hides unreadable project agents", func(t *testing.T) {
		resp, body := healthSummaryAsUser(t, srv, alphaMember)
		assert.Equal(t, HealthStatusHealthy, resp.Status)
		require.NotNil(t, resp.AgentVersionSkew)
		assert.Equal(t, 1, resp.AgentVersionSkew.Total)
		require.Len(t, resp.AgentVersionSkew.Items, 1)
		assert.Equal(t, agAlphaSkew.ID, resp.AgentVersionSkew.Items[0].AgentID)
		assert.NotContains(t, body, agBetaSkew.ID)
		assert.NotContains(t, body, "beta-skew")
	})

	t.Run("experiment disabled: section and attention items are omitted", func(t *testing.T) {
		setAgentVersionSkewVisibilityExperiment(t, srv, false)
		t.Cleanup(func() { setAgentVersionSkewVisibilityExperiment(t, srv, true) })

		rr := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		body := rr.Body.String()

		var resp HealthSummaryResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Nil(t, resp.AgentVersionSkew)
		assert.NotContains(t, body, `"agent_version_skew"`)
		for _, a := range resp.Attention {
			assert.NotEqual(t, HealthAttentionAgentImageSkew, a.Kind)
		}
	})
}
