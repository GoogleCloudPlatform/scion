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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectSettings_GetEmpty(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var settings hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&settings))
	assert.Empty(t, settings.DefaultTemplate)
	assert.Empty(t, settings.DefaultHarnessConfig)
	assert.Nil(t, settings.TelemetryEnabled)
}

func TestProjectSettings_PutAndGet(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	telemetry := true
	putBody := hubclient.ProjectSettings{
		DefaultTemplate:      "my-template",
		DefaultHarnessConfig: "claude-default",
		TelemetryEnabled:     &telemetry,
	}

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var putResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&putResp))
	assert.Equal(t, "my-template", putResp.DefaultTemplate)
	assert.Equal(t, "claude-default", putResp.DefaultHarnessConfig)
	require.NotNil(t, putResp.TelemetryEnabled)
	assert.True(t, *putResp.TelemetryEnabled)

	// GET should return persisted values
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var getResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&getResp))
	assert.Equal(t, "my-template", getResp.DefaultTemplate)
	assert.Equal(t, "claude-default", getResp.DefaultHarnessConfig)
	require.NotNil(t, getResp.TelemetryEnabled)
	assert.True(t, *getResp.TelemetryEnabled)
}

func TestProjectSettings_ClearValues(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	// Set values first
	telemetry := true
	putBody := hubclient.ProjectSettings{
		DefaultTemplate:      "my-template",
		DefaultHarnessConfig: "claude-default",
		TelemetryEnabled:     &telemetry,
	}
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code)

	// Clear by sending explicit empty values
	clearBody := json.RawMessage(`{"defaultTemplate":"","defaultHarnessConfig":"","telemetryEnabled":null}`)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", clearBody)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Empty(t, resp.DefaultTemplate)
	assert.Empty(t, resp.DefaultHarnessConfig)
	assert.Nil(t, resp.TelemetryEnabled)
}

func TestProjectSettings_DefaultLimits(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	putBody := hubclient.ProjectSettings{
		DefaultMaxTurns:      api.IntPtr(100),
		DefaultMaxModelCalls: api.IntPtr(500),
		DefaultMaxDuration:   "2h",
		DefaultResources: &hubclient.ProjectResourceSpec{
			Requests: &hubclient.ProjectResourceList{CPU: "500m", Memory: "1Gi"},
			Limits:   &hubclient.ProjectResourceList{CPU: "2", Memory: "4Gi"},
			Disk:     "10Gi",
		},
	}

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var putResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&putResp))
	assert.Equal(t, api.IntPtr(100), putResp.DefaultMaxTurns)
	assert.Equal(t, api.IntPtr(500), putResp.DefaultMaxModelCalls)
	assert.Equal(t, "2h", putResp.DefaultMaxDuration)
	require.NotNil(t, putResp.DefaultResources)
	require.NotNil(t, putResp.DefaultResources.Requests)
	assert.Equal(t, "500m", putResp.DefaultResources.Requests.CPU)
	assert.Equal(t, "1Gi", putResp.DefaultResources.Requests.Memory)
	require.NotNil(t, putResp.DefaultResources.Limits)
	assert.Equal(t, "2", putResp.DefaultResources.Limits.CPU)
	assert.Equal(t, "4Gi", putResp.DefaultResources.Limits.Memory)
	assert.Equal(t, "10Gi", putResp.DefaultResources.Disk)

	// GET should return persisted values
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var getResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&getResp))
	assert.Equal(t, api.IntPtr(100), getResp.DefaultMaxTurns)
	assert.Equal(t, api.IntPtr(500), getResp.DefaultMaxModelCalls)
	assert.Equal(t, "2h", getResp.DefaultMaxDuration)
	require.NotNil(t, getResp.DefaultResources)
	assert.Equal(t, "10Gi", getResp.DefaultResources.Disk)
}

func TestProjectSettings_ClearDefaultLimits(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	// Set values first
	putBody := hubclient.ProjectSettings{
		DefaultMaxTurns:      api.IntPtr(100),
		DefaultMaxModelCalls: api.IntPtr(500),
		DefaultMaxDuration:   "2h",
	}
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code)

	// Clear by sending null for the count limits (0 is Unlimited,
	// ptone/scion#3925) and empty values for the rest.
	clearBody := json.RawMessage(`{"defaultMaxTurns":null,"defaultMaxModelCalls":null,"defaultMaxDuration":"","defaultResources":{}}`)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", clearBody)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Nil(t, resp.DefaultMaxTurns)
	assert.Nil(t, resp.DefaultMaxModelCalls)
	assert.Empty(t, resp.DefaultMaxDuration)
	assert.Nil(t, resp.DefaultResources)
}

func TestApplyProjectDefaults_HarnessConfig(t *testing.T) {
	t.Run("applies default harness config when empty", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{
				"scion.io/default-harness-config": "claude-default",
			},
		}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)
		assert.Equal(t, "claude-default", ac.HarnessConfig)
	})

	t.Run("does not override explicit harness config", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{
				"scion.io/default-harness-config": "claude-default",
			},
		}
		ac := &store.AgentAppliedConfig{HarnessConfig: "custom-config"}
		applyProjectDefaults(ac, project)
		assert.Equal(t, "custom-config", ac.HarnessConfig)
	})

	t.Run("nil project is safe", func(t *testing.T) {
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, nil)
		assert.Empty(t, ac.HarnessConfig)
	})

	t.Run("nil annotations is safe", func(t *testing.T) {
		project := &store.Project{}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)
		assert.Empty(t, ac.HarnessConfig)
	})
}

func TestApplyProjectDefaults_HarnessAuth(t *testing.T) {
	t.Run("applies default harness auth when empty", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{
				"scion.io/default-harness-auth": "vertex-ai",
			},
		}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)
		assert.Equal(t, "vertex-ai", ac.HarnessAuth)
	})

	t.Run("does not override explicit harness auth", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{
				"scion.io/default-harness-auth": "vertex-ai",
			},
		}
		ac := &store.AgentAppliedConfig{HarnessAuth: "api-key"}
		applyProjectDefaults(ac, project)
		assert.Equal(t, "api-key", ac.HarnessAuth)
	})

	t.Run("nil project is safe", func(t *testing.T) {
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, nil)
		assert.Empty(t, ac.HarnessAuth)
	})

	t.Run("nil annotations is safe", func(t *testing.T) {
		project := &store.Project{}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)
		assert.Empty(t, ac.HarnessAuth)
	})

	t.Run("no default set leaves auth empty", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{},
		}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)
		assert.Empty(t, ac.HarnessAuth)
	})
}

// TestProjectSettings_DefaultHarnessAuth_RoundTrip verifies the annotation
// round-trip: PUT stores the value, GET returns it, empty PUT clears it.
func TestProjectSettings_DefaultHarnessAuth_RoundTrip(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	putBody := hubclient.ProjectSettings{
		DefaultHarnessAuth: "vertex-ai",
	}

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var putResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&putResp))
	assert.Equal(t, "vertex-ai", putResp.DefaultHarnessAuth)

	// GET should return persisted value
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var getResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&getResp))
	assert.Equal(t, "vertex-ai", getResp.DefaultHarnessAuth)

	// Clear by sending explicit empty value
	clearBody := json.RawMessage(`{"defaultHarnessAuth":""}`)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", clearBody)
	require.Equal(t, http.StatusOK, rec.Code)

	var clearResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clearResp))
	assert.Empty(t, clearResp.DefaultHarnessAuth)
}

// TestHarnessAuth_Precedence_ProjectBeatsHub verifies the full precedence chain:
// project default beats hub default when per-agent is empty.
func TestHarnessAuth_Precedence_ProjectBeatsHub(t *testing.T) {
	project := &store.Project{
		Annotations: map[string]string{
			"scion.io/default-harness-auth": "oauth-token",
		},
	}

	ac := &store.AgentAppliedConfig{}

	// Step 1: project defaults fill first
	applyProjectDefaults(ac, project)
	assert.Equal(t, "oauth-token", ac.HarnessAuth,
		"project default should fill empty HarnessAuth")

	// Step 2: hub defaults run after — should NOT override the project value
	applyHubAgentDefaults(ac, opsettings.AgentDefaultsSettings{
		DefaultHarnessAuth: "vertex-ai",
	})
	assert.Equal(t, "oauth-token", ac.HarnessAuth,
		"hub default must not override project default")
}

// TestHarnessAuth_Precedence_ExplicitBeatsAll verifies that an explicit per-agent
// harnessAuth beats both project and hub defaults.
func TestHarnessAuth_Precedence_ExplicitBeatsAll(t *testing.T) {
	project := &store.Project{
		Annotations: map[string]string{
			"scion.io/default-harness-auth": "oauth-token",
		},
	}

	ac := &store.AgentAppliedConfig{HarnessAuth: "api-key"}

	applyProjectDefaults(ac, project)
	assert.Equal(t, "api-key", ac.HarnessAuth,
		"explicit per-agent should beat project default")

	applyHubAgentDefaults(ac, opsettings.AgentDefaultsSettings{
		DefaultHarnessAuth: "vertex-ai",
	})
	assert.Equal(t, "api-key", ac.HarnessAuth,
		"explicit per-agent should beat hub default")
}

// TestHarnessAuth_Precedence_HubFillsWhenBothEmpty verifies that the hub default
// fills when both per-agent and project defaults are empty.
func TestHarnessAuth_Precedence_HubFillsWhenBothEmpty(t *testing.T) {
	project := &store.Project{
		Annotations: map[string]string{},
	}

	ac := &store.AgentAppliedConfig{}

	applyProjectDefaults(ac, project)
	assert.Empty(t, ac.HarnessAuth,
		"no project default → HarnessAuth stays empty")

	applyHubAgentDefaults(ac, opsettings.AgentDefaultsSettings{
		DefaultHarnessAuth: "vertex-ai",
	})
	assert.Equal(t, "vertex-ai", ac.HarnessAuth,
		"hub default should fill when both per-agent and project are empty")
}

// TestHarnessAuth_Precedence_NoDefaultUnchanged verifies that when no default
// is set at any level, behavior is unchanged (harnessAuth stays empty).
func TestHarnessAuth_Precedence_NoDefaultUnchanged(t *testing.T) {
	project := &store.Project{
		Annotations: map[string]string{},
	}

	ac := &store.AgentAppliedConfig{}

	applyProjectDefaults(ac, project)
	applyHubAgentDefaults(ac, opsettings.AgentDefaultsSettings{})

	assert.Empty(t, ac.HarnessAuth,
		"no defaults at any level → HarnessAuth stays empty")
}

func TestProjectSettings_DefaultModel(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	putBody := hubclient.ProjectSettings{
		DefaultModel: "claude-sonnet-5",
	}

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var putResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&putResp))
	assert.Equal(t, "claude-sonnet-5", putResp.DefaultModel)

	// GET should return persisted value
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var getResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&getResp))
	assert.Equal(t, "claude-sonnet-5", getResp.DefaultModel)

	// Clear by sending explicit empty value
	clearBody := json.RawMessage(`{"defaultModel":""}`)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", clearBody)
	require.Equal(t, http.StatusOK, rec.Code)

	var clearResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&clearResp))
	assert.Empty(t, clearResp.DefaultModel)
}

func TestApplyProjectDefaults_Model(t *testing.T) {
	t.Run("applies default model when empty", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{
				"scion.io/default-model": "claude-sonnet-5",
			},
		}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)
		assert.Equal(t, "claude-sonnet-5", ac.Model)
	})

	t.Run("does not override explicit model", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{
				"scion.io/default-model": "claude-sonnet-5",
			},
		}
		ac := &store.AgentAppliedConfig{Model: "claude-opus-4"}
		applyProjectDefaults(ac, project)
		assert.Equal(t, "claude-opus-4", ac.Model)
	})
}

// TestApplyProjectDefaults_ActiveProfile pins the project tier of the profile
// precedence chain. scion.io/active-profile was parsed
// (projectSettingsFromAnnotations) and persisted
// (applyProjectSettingsToAnnotations) but never applied to any agent — the
// annotation had no read site outside its defining file, so setting it in the
// Project Settings UI did nothing.
//
// The request tier already worked and must keep working: the agent-create path
// stamps AppliedConfig.Profile from req.Profile in handlers_agent_create_helpers.go.
// Hence the only-if-unset guard, matching the Model and HarnessConfig siblings.
func TestApplyProjectDefaults_ActiveProfile(t *testing.T) {
	t.Run("does not apply retired active profile annotation", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{
				"scion.io/active-profile": "k8s-prod",
			},
		}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)
		assert.Empty(t, ac.Profile,
			"retired active-profile annotation should not reach AppliedConfig")
	})

	t.Run("does not override explicit profile", func(t *testing.T) {
		project := &store.Project{
			Annotations: map[string]string{
				"scion.io/active-profile": "k8s-prod",
			},
		}
		ac := &store.AgentAppliedConfig{Profile: "docker-local"}
		applyProjectDefaults(ac, project)
		assert.Equal(t, "docker-local", ac.Profile,
			"an explicit request-level profile outranks the project annotation")
	})

	t.Run("no annotation leaves profile untouched", func(t *testing.T) {
		project := &store.Project{Annotations: map[string]string{}}
		ac := &store.AgentAppliedConfig{Profile: "docker-local"}
		applyProjectDefaults(ac, project)
		assert.Equal(t, "docker-local", ac.Profile)
	})

	t.Run("no annotation and no explicit value leaves profile empty", func(t *testing.T) {
		project := &store.Project{Annotations: map[string]string{}}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)
		assert.Empty(t, ac.Profile)
	})
}

// allResourceAnnotations is the full set of project resource defaults, used by
// the merge tests below so that each case can show exactly which fields
// survive.
func allResourceAnnotations() map[string]string {
	return map[string]string{
		"scion.io/default-resources-cpu-request":    "500m",
		"scion.io/default-resources-memory-request": "1Gi",
		"scion.io/default-resources-cpu-limit":      "2",
		"scion.io/default-resources-memory-limit":   "4Gi",
		"scion.io/default-resources-disk":           "10Gi",
	}
}

// TestApplyProjectDefaults_ResourcesMerge pins the per-field merge. The
// previous implementation replaced the whole ResourceSpec only when
// InlineConfig.Resources was nil, so a template that set any single field
// discarded every project default — including ones it said nothing about.
// MaxTurns/MaxModelCalls/MaxDuration ten lines above have always merged per
// field; resources now match.
func TestApplyProjectDefaults_ResourcesMerge(t *testing.T) {
	t.Run("applies all project resources when inline has none", func(t *testing.T) {
		project := &store.Project{Annotations: allResourceAnnotations()}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)

		require.NotNil(t, ac.InlineConfig)
		require.NotNil(t, ac.InlineConfig.Resources)
		assert.Equal(t, "500m", ac.InlineConfig.Resources.Requests.CPU)
		assert.Equal(t, "1Gi", ac.InlineConfig.Resources.Requests.Memory)
		assert.Equal(t, "2", ac.InlineConfig.Resources.Limits.CPU)
		assert.Equal(t, "4Gi", ac.InlineConfig.Resources.Limits.Memory)
		assert.Equal(t, "10Gi", ac.InlineConfig.Resources.Disk)
	})

	// The headline case: one inline field must not wipe out the other four.
	t.Run("partial inline resources fall through per field", func(t *testing.T) {
		project := &store.Project{Annotations: allResourceAnnotations()}
		ac := &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				Resources: &api.ResourceSpec{
					Limits: api.ResourceList{Memory: "8Gi"},
				},
			},
		}
		applyProjectDefaults(ac, project)

		require.NotNil(t, ac.InlineConfig.Resources)
		assert.Equal(t, "8Gi", ac.InlineConfig.Resources.Limits.Memory,
			"the agent/template value must still win for the field it sets")
		assert.Equal(t, "500m", ac.InlineConfig.Resources.Requests.CPU,
			"unrelated project defaults must survive")
		assert.Equal(t, "1Gi", ac.InlineConfig.Resources.Requests.Memory)
		assert.Equal(t, "2", ac.InlineConfig.Resources.Limits.CPU)
		assert.Equal(t, "10Gi", ac.InlineConfig.Resources.Disk)
	})

	t.Run("fully specified inline resources are untouched", func(t *testing.T) {
		project := &store.Project{Annotations: allResourceAnnotations()}
		ac := &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				Resources: &api.ResourceSpec{
					Requests: api.ResourceList{CPU: "100m", Memory: "256Mi"},
					Limits:   api.ResourceList{CPU: "1", Memory: "512Mi"},
					Disk:     "1Gi",
				},
			},
		}
		applyProjectDefaults(ac, project)

		assert.Equal(t, "100m", ac.InlineConfig.Resources.Requests.CPU)
		assert.Equal(t, "256Mi", ac.InlineConfig.Resources.Requests.Memory)
		assert.Equal(t, "1", ac.InlineConfig.Resources.Limits.CPU)
		assert.Equal(t, "512Mi", ac.InlineConfig.Resources.Limits.Memory)
		assert.Equal(t, "1Gi", ac.InlineConfig.Resources.Disk)
	})

	// A project that sets only some fields must not invent values for the rest.
	t.Run("partial project resources leave unset fields empty", func(t *testing.T) {
		project := &store.Project{Annotations: map[string]string{
			"scion.io/default-resources-disk": "10Gi",
		}}
		ac := &store.AgentAppliedConfig{}
		applyProjectDefaults(ac, project)

		require.NotNil(t, ac.InlineConfig)
		require.NotNil(t, ac.InlineConfig.Resources)
		assert.Equal(t, "10Gi", ac.InlineConfig.Resources.Disk)
		assert.Empty(t, ac.InlineConfig.Resources.Requests.CPU)
		assert.Empty(t, ac.InlineConfig.Resources.Requests.Memory)
		assert.Empty(t, ac.InlineConfig.Resources.Limits.CPU)
		assert.Empty(t, ac.InlineConfig.Resources.Limits.Memory)
	})

	t.Run("no project resource annotations leaves inline resources alone", func(t *testing.T) {
		project := &store.Project{Annotations: map[string]string{
			"scion.io/default-max-turns": "5",
		}}
		ac := &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				Resources: &api.ResourceSpec{Disk: "1Gi"},
			},
		}
		applyProjectDefaults(ac, project)

		require.NotNil(t, ac.InlineConfig.Resources)
		assert.Equal(t, "1Gi", ac.InlineConfig.Resources.Disk)
		assert.Empty(t, ac.InlineConfig.Resources.Requests.CPU)
		assert.Equal(t, api.IntPtr(5), ac.InlineConfig.MaxTurns)
	})

	// An inline count limit of 0 is the request's explicit "no limit"
	// (ptone/scion#5605): the project default does not overwrite it, and
	// fills only an unset one.
	t.Run("project default limit keeps an inline Unlimited", func(t *testing.T) {
		project := &store.Project{Annotations: map[string]string{
			"scion.io/default-max-turns":       "5",
			"scion.io/default-max-model-calls": "6",
		}}
		ac := &store.AgentAppliedConfig{InlineConfig: &api.ScionConfig{MaxTurns: api.IntPtr(0)}}
		applyProjectDefaults(ac, project)
		assert.Equal(t, api.IntPtr(0), ac.InlineConfig.MaxTurns)
		assert.Equal(t, api.IntPtr(6), ac.InlineConfig.MaxModelCalls)

		unset := &store.AgentAppliedConfig{InlineConfig: &api.ScionConfig{}}
		applyProjectDefaults(unset, project)
		assert.Equal(t, api.IntPtr(5), unset.InlineConfig.MaxTurns)
	})

	// The merge must not alias the project's spec into the agent's config:
	// projectResourceSpecToAPI allocates per call, but a future refactor that
	// returned a shared pointer would let one agent's mutation leak into the
	// next. Pinning it here makes that a test failure rather than a data race.
	t.Run("merged spec is not shared between agents", func(t *testing.T) {
		project := &store.Project{Annotations: allResourceAnnotations()}

		first := &store.AgentAppliedConfig{}
		applyProjectDefaults(first, project)
		second := &store.AgentAppliedConfig{}
		applyProjectDefaults(second, project)

		require.NotNil(t, first.InlineConfig.Resources)
		require.NotNil(t, second.InlineConfig.Resources)
		assert.NotSame(t, first.InlineConfig.Resources, second.InlineConfig.Resources)

		first.InlineConfig.Resources.Disk = "mutated"
		assert.Equal(t, "10Gi", second.InlineConfig.Resources.Disk,
			"mutating one agent's resources must not affect another's")
	})
}

// This test previously PUT "sa-123" — an ID that did not exist — and asserted
// 200, which pinned the unvalidated write as correct behaviour. It now uses a
// real verified SA; the rejection cases live in the tests below.
func TestProjectSettings_DefaultGCPIdentity(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)
	sa := newSettingsTestSA(t, s, project.ID, "sa-default")

	putBody := hubclient.ProjectSettings{
		DefaultGCPIdentityMode:             "assign",
		DefaultGCPIdentityServiceAccountID: sa.ID,
	}

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var putResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&putResp))
	assert.Equal(t, "assign", putResp.DefaultGCPIdentityMode)
	assert.Equal(t, sa.ID, putResp.DefaultGCPIdentityServiceAccountID)

	// GET should return persisted values
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var getResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&getResp))
	assert.Equal(t, "assign", getResp.DefaultGCPIdentityMode)
	assert.Equal(t, sa.ID, getResp.DefaultGCPIdentityServiceAccountID)
}

func TestProjectSettings_ClearDefaultGCPIdentity(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	// Set values first. (Saving a passthrough default needs an embedded
	// broker and the setter's passthrough authority; block needs neither.)
	putBody := hubclient.ProjectSettings{
		DefaultGCPIdentityMode:             "block",
		DefaultGCPIdentityServiceAccountID: "",
	}
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code)

	// Clear by sending explicit empty values
	clearBody := json.RawMessage(`{"defaultGCPIdentityMode":"","defaultGCPIdentityServiceAccountID":""}`)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", clearBody)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Empty(t, resp.DefaultGCPIdentityMode)
	assert.Empty(t, resp.DefaultGCPIdentityServiceAccountID)
}

// The tests below cover #22: the settings PUT used to store
// DefaultGCPIdentityServiceAccountID unvalidated and return 200, after which
// createAgentInProject silently fell back to metadataMode=block. Each case is a
// value that would have been accepted before and produced that silent failure.

func TestProjectSettings_DefaultGCPIdentity_RejectsUnknownSA(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityServiceAccountID: "no-such-sa"})
	require.Equal(t, http.StatusBadRequest, rec.Code,
		"a default pointing at a nonexistent SA must be refused at write time; got: %s", rec.Body.String())

	// The bad value must not have been persisted.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var got hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Empty(t, got.DefaultGCPIdentityServiceAccountID)
}

// Not-found and not-reachable must be indistinguishable, or the PUT becomes an
// existence oracle: a project owner could enumerate other projects' SA IDs by
// watching which ones fail differently.
func TestProjectSettings_DefaultGCPIdentity_OtherProjectSAIsNotAnOracle(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	other := &store.Project{
		ID:   tid("other-project-" + t.Name()),
		Name: "Other Project",
		Slug: "other-project",
	}
	require.NoError(t, s.CreateProject(t.Context(), other))
	otherSA := newSettingsTestSA(t, s, other.ID, "sa-elsewhere")

	recOther := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityServiceAccountID: otherSA.ID})
	require.Equal(t, http.StatusBadRequest, recOther.Code,
		"another project's SA must not be settable as this project's default; got: %s", recOther.Body.String())

	recUnknown := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityServiceAccountID: "no-such-sa"})
	require.Equal(t, http.StatusBadRequest, recUnknown.Code)

	assert.Equal(t, recUnknown.Body.String(), recOther.Body.String(),
		"an SA that exists elsewhere and one that does not exist must be indistinguishable to the caller")
}

func TestProjectSettings_DefaultGCPIdentity_RejectsUnverifiedSA(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	sa := &store.GCPServiceAccount{
		ID:        tid("sa-unverified-" + t.Name()),
		Scope:     store.ScopeProject,
		ScopeID:   project.ID,
		Email:     "unverified@proj.iam.gserviceaccount.com",
		ProjectID: "gcp-proj",
		Verified:  false,
		CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(t.Context(), sa))

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityServiceAccountID: sa.ID})
	require.Equal(t, http.StatusBadRequest, rec.Code,
		"consumption requires sa.Verified, so the write must too; got: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "not verified",
		"this SA is already readable by the caller, so naming the reason discloses nothing")
}

// The crossing case: hub-scoped AND unverified. The scope gate passes here —
// a hub-scoped account is reachable from every project — so verification is
// the only thing left refusing it.
//
// Worth its own test rather than folding into _RejectsUnverifiedSA above,
// which uses a project-scoped account and would therefore still pass if the
// scope check alone rejected the write and verification were never consulted.
// Only this combination can tell those two apart.
//
// This case arrived from the other side. It was covered at the consumption
// site (TestAgentCreate_UnverifiedHubScopedDefault_FallsThroughToBlock) and
// not at the write site; that test used to install its default through this
// very route, so #22 turned it red and exposed the gap. Both ends now assert
// it independently.
func TestProjectSettings_DefaultGCPIdentity_RejectsUnverifiedHubScopedSA(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	sa := &store.GCPServiceAccount{
		ID:      tid("sa-hub-unverified-" + t.Name()),
		Scope:   store.ScopeHub,
		ScopeID: "some-hub-instance", // Provenance only; never compared.
		Email:   "hub-unverified@proj.iam.gserviceaccount.com",

		ProjectID: "gcp-proj",
		Verified:  false,
		CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(t.Context(), sa))

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityServiceAccountID: sa.ID})
	require.Equal(t, http.StatusBadRequest, rec.Code,
		"hub scope makes an account reachable, not usable; it must still be verified. got: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "not verified",
		"the refusal must name verification, not reachability: a hub-scoped account IS reachable here, "+
			"and reporting it as unavailable would send an operator looking for a scope problem that does not exist")
}

// mode=assign with no SA is the same defect in different clothes: the
// consumption path falls straight through to block.
func TestProjectSettings_DefaultGCPIdentity_RejectsAssignModeWithoutSA(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityMode: "assign"})
	require.Equal(t, http.StatusBadRequest, rec.Code,
		"mode=assign with no service account saves a setting that does nothing; got: %s", rec.Body.String())
}

// Clearing must always be permitted: it is the operator's only escape from a
// value that has since gone bad (SA deleted or un-verified after being set).
func TestProjectSettings_DefaultGCPIdentity_ClearingAlwaysAllowed(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)
	sa := newSettingsTestSA(t, s, project.ID, "sa-to-clear")

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityMode: "assign", DefaultGCPIdentityServiceAccountID: sa.ID})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"defaultGCPIdentityMode":"","defaultGCPIdentityServiceAccountID":""}`))
	require.Equal(t, http.StatusOK, rec.Code, "clearing must never be blocked; got: %s", rec.Body.String())

	var got hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Empty(t, got.DefaultGCPIdentityServiceAccountID)
}

// linkTestBrokerForSettings creates a broker with one profile of the given
// runtime type and links it to project as a provider.
func linkTestBrokerForSettings(t *testing.T, s store.Store, project *store.Project, name, runtimeType string) {
	t.Helper()
	createTestBroker(t, s, name+"-"+t.Name(), name, "",
		[]store.BrokerProfile{{Name: "default", Type: runtimeType, Available: true}}, nil)
	require.NoError(t, s.AddProjectProvider(t.Context(), &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   tid(name + "-" + t.Name()),
		BrokerName: name,
		Status:     store.BrokerStatusOnline,
	}))
}

// A block default is accepted for a project whose brokers are all
// Kubernetes, under every spelling the runtime factory accepts, and is
// stored: Kubernetes brokers run block agents as the block KSA or the
// namespace default KSA (ptone/scion#4067).
func TestProjectSettings_DefaultGCPIdentity_AcceptsBlockForKubernetesBoundProject(t *testing.T) {
	for _, runtimeType := range []string{"kubernetes", "k8s", "remote"} {
		t.Run(runtimeType, func(t *testing.T) {
			srv, s := testServer(t)
			project := createTestProjectForSettings(t, s)
			linkTestBrokerForSettings(t, s, project, "gcp-identity-k8s-broker", runtimeType)

			rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
				hubclient.ProjectSettings{DefaultGCPIdentityMode: "block"})
			require.Equal(t, http.StatusOK, rec.Code,
				"a block default must be accepted for a Kubernetes-bound project; got: %s", rec.Body.String())

			rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
			require.Equal(t, http.StatusOK, rec.Code)
			var got hubclient.ProjectSettings
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
			assert.Equal(t, "block", got.DefaultGCPIdentityMode)
		})
	}
}

func TestProjectSettings_DefaultGCPIdentity_AcceptsBlockForDockerBoundProject(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)
	linkTestBrokerForSettings(t, s, project, "gcp-identity-docker-broker", "docker")

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityMode: "block"})
	require.Equal(t, http.StatusOK, rec.Code,
		"block must remain available for a docker-bound project; got: %s", rec.Body.String())

	var got hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, "block", got.DefaultGCPIdentityMode)
}

// A stored block default on a project that later becomes Kubernetes-bound
// stays readable, survives a re-save alongside an unrelated change, and can
// be cleared and set again.
func TestProjectSettings_DefaultGCPIdentity_StoredBlockOnProjectThatBecomesKubernetesBound(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityMode: "block"})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	// The project only becomes Kubernetes-bound afterward.
	linkTestBrokerForSettings(t, s, project, "gcp-identity-later-k8s", "kubernetes")

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var got hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, "block", got.DefaultGCPIdentityMode, "stored block defaults are not rewritten")

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityMode: "block", DefaultTemplate: "some-template"})
	require.Equal(t, http.StatusOK, rec.Code, "re-saving a stored block value must succeed; body: %s", rec.Body.String())
	got = hubclient.ProjectSettings{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, "block", got.DefaultGCPIdentityMode)
	assert.Equal(t, "some-template", got.DefaultTemplate)

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"defaultGCPIdentityMode":""}`))
	require.Equal(t, http.StatusOK, rec.Code, "clearing must always succeed; body: %s", rec.Body.String())

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityMode: "block"})
	require.Equal(t, http.StatusOK, rec.Code,
		"a new block selection must be accepted on a Kubernetes-bound project; body: %s", rec.Body.String())
}

// TestProjectSettings_HubScopedDefaultIsAcceptedAndConsumed pins that the write
// site and the consumption site AGREE about hub-scoped service accounts.
//
// It was originally written to pin their DISAGREEMENT. The #22 validator admits
// a hub-scoped SA — correct under Q5 option A, where such an account is
// legitimately pickable in any project — while handlers_agents_core.go:655 still
// used bare `sa.ScopeID == projectID` and silently fell through to block. Both
// halves were asserted so that converting :655 would turn this test RED and
// reach whoever did the conversion.
//
// It worked: step 4 of the Goal 2 landing sequence (a44b2950) landed and half B
// failed on exactly the assertion that named it. Half B now expects assign. Half
// A was never in question — the validator was always the correct side.
//
// Keep both halves asserted together. The value here is not either behaviour on
// its own; it is that a hub-scoped default which is ACCEPTED at write time is
// also HONOURED at creation time. If those two ever diverge again, in either
// direction, this is the test that says so.
func TestProjectSettings_HubScopedDefaultIsAcceptedAndConsumed(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s, project := setupCreateAgentServer(t, disp)

	// The D4 mode coupling gate (sa_assign_gate.go) requires
	// gcpIamCheckMode=enforce for hub-scoped SA assignment. Wire it up
	// so that half B's agent creation passes the gate.
	enforceSAAssign(srv, store.NewFakeCallerPermissionChecker().AllowTarget("hub-default@hub.iam.gserviceaccount.com"))

	hubSA := &store.GCPServiceAccount{
		ID:                 tid("sa-hub-default-" + t.Name()),
		Scope:              store.ScopeHub,
		ScopeID:            "hub-instance-1",
		Email:              "hub-default@hub.iam.gserviceaccount.com",
		ProjectID:          "hub-gcp-project",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedAt:          time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(t.Context(), hubSA))

	// Half A — the validator admits it.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{
			DefaultGCPIdentityMode:             store.GCPMetadataModeAssign,
			DefaultGCPIdentityServiceAccountID: hubSA.ID,
		})
	require.Equal(t, http.StatusOK, rec.Code,
		"a hub-scoped SA is pickable in any project under Q5 option A; got: %s", rec.Body.String())

	// Guard against a vacuous pass: half B would also see "block" if the setting
	// had simply not persisted, which would make this test green for the wrong
	// reason and useless as a tripwire.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var saved hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&saved))
	require.Equal(t, hubSA.ID, saved.DefaultGCPIdentityServiceAccountID,
		"the hub-scoped default must actually be stored for half B to mean anything")
	require.Equal(t, store.GCPMetadataModeAssign, saved.DefaultGCPIdentityMode)

	// Half B — consumption honours it.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "hub-default-agent",
		ProjectID: project.ID,
		Task:      "do something",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var resp CreateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Agent.AppliedConfig.GCPIdentity)
	assert.Equal(t, store.GCPMetadataModeAssign, resp.Agent.AppliedConfig.GCPIdentity.MetadataMode,
		"a hub-scoped default accepted by the PUT must be honoured at agent creation; "+
			"if this is 'block' again, the write and consumption sites have diverged")
	assert.Equal(t, hubSA.ID, resp.Agent.AppliedConfig.GCPIdentity.ServiceAccountID)
	assert.Equal(t, hubSA.Email, resp.Agent.AppliedConfig.GCPIdentity.ServiceAccountEmail)
}

// TestGCPServiceAccount_HubScopedCreateStillRejected is a DELIBERATE TRIPWIRE for
// the ordering of the Goal 2 landing sequence. It asserts that a feature does not
// exist yet, which is why it explains itself at length.
//
// The sequence is strict:
//
//	step 1 — P0.4 assign grant baseline, both arms
//	step 2 — convert the assignment authorization from ActionRead to ActionAssign
//	step 3 — relocate the reachability predicate to pkg/store        [LANDED]
//	step 4 — convert the three assign sites to it                    [LANDED]
//	step 5 — item A, POST scope=hub
//
// THE HOLD ON ITEM A IS A SECURITY HOLD, AND IT NOW HANGS ON STEP 2 — NOT ON
// STEPS 3 AND 4, WHICH HAVE LANDED. The distinction matters, because a comment
// naming only 3 and 4 would describe a hold that no longer exists for the reason
// it gives, which is worse than no comment.
//
// What changed: before step 4, an early item A was merely broken. The assign
// sites compared sa.ScopeID against the project ID, so a hub-scoped SA was
// refused with a fail-closed 400. Step 4 removed that 400 by design. What now
// stands between a hub-scoped SA and assignment is the ActionRead check alone.
//
// FOR A HUMAN CALLER that check passes for every hub member: the SA resource is
// parentless, so the project-owner bypass is skipped, and hub-member-read-all
// ("*", read+list) matches it because matchesResource has no arm for a "hub"
// ScopeType and falls through to true; every user is put in hub-members on
// login. FOR AN AGENT CALLER it DENIES — principals come from the agent's own
// groups, which never include hub-members, so the wildcard policy is never
// fetched, and the read baseline then requires a non-empty project ID that a
// parentless resource cannot supply.
//
// State the caller. Hub scope REMOVES confinement for humans and ADDS it for
// agents, so any unqualified sentence about "the gate" here is half wrong —
// including the one this paragraph replaced, which said "every hub member" flat
// (corrected by sa-arch at 9427fa19 after aid-em caught it).
//
// The hold does not weaken: the human path alone is the exposure. Landing item A
// before step 2 does not produce a feature that half-works. It produces
// hub-scoped credentials assignable by any HUMAN member of any project: the
// cross-project exposure of design 8.2, live. Step 2 is what closes it, because
// the ActionAssign arm is project-scoped and a project-scoped policy cannot match
// P9: TestGCPServiceAccount_HubScopedCreateStillRejected removed.
// The tripwire was a deliberate hold until step 2 (ActionAssign conversion)
// landed and hub-scoped BYO registration could safely open. P9 completes
// that: hub-scoped BYO registration is now live, guarded by hub membership at
// registration and by mode coupling + actAs at assignment. The prerequisite
// tests (PlainHubMemberAllowed, FormerHubMemberCreatorDenied) are green.

func TestApplyProjectDefaults_GCPIdentityNotApplied(t *testing.T) {
	// applyProjectDefaults does NOT apply GCP identity — that's handled
	// directly in createAgentInProject. This test verifies it doesn't interfere.
	project := &store.Project{
		Annotations: map[string]string{
			"scion.io/default-gcp-identity-mode":               "passthrough",
			"scion.io/default-gcp-identity-service-account-id": "sa-123",
		},
	}
	ac := &store.AgentAppliedConfig{}
	applyProjectDefaults(ac, project)
	// GCP identity should NOT be set by applyProjectDefaults
	assert.Nil(t, ac.GCPIdentity)
}

func TestProjectSettings_NotFound(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/nonexistent/settings", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestProjectSettings_MaxAgentRole_PutAndGet(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	putBody := hubclient.ProjectSettings{
		MaxAgentRole: "readonly",
	}

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var putResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&putResp))
	assert.Equal(t, "readonly", putResp.MaxAgentRole)

	// GET should return persisted value
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var getResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&getResp))
	assert.Equal(t, "readonly", getResp.MaxAgentRole)
}

func TestProjectSettings_MaxAgentRole_InvalidReturns400(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	putBody := hubclient.ProjectSettings{
		MaxAgentRole: "superadmin",
	}

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "maxAgentRole")
}

func TestProjectSettings_MaxAgentRole_ClearValue(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	// Set it first
	putBody := hubclient.ProjectSettings{MaxAgentRole: "readonly"}
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", putBody)
	require.Equal(t, http.StatusOK, rec.Code)

	// Clear it with an explicit empty value (absent would keep it)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"maxAgentRole":""}`))
	require.Equal(t, http.StatusOK, rec.Code)

	var getResp hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&getResp))
	assert.Empty(t, getResp.MaxAgentRole)
}

// A PUT that carries only the per-profile map must leave the project-wide
// default GCP identity alone. The handler used to treat the omitted mode and
// service account as empty and delete both.
func TestProjectSettings_PartialPutKeepsDefaultGCPIdentity(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)
	sa := newSettingsTestSA(t, s, project.ID, "sa-wide")
	profileSA := newSettingsTestSA(t, s, project.ID, "sa-profile")

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityMode: "assign", DefaultGCPIdentityServiceAccountID: sa.ID})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	// Retired per-profile identity field is rejected with 400.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		map[string]any{"defaultGCPIdentityServiceAccountIDByProfile": map[string]string{"k8s": profileSA.ID}})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var got hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, "assign", got.DefaultGCPIdentityMode)
	assert.Equal(t, sa.ID, got.DefaultGCPIdentityServiceAccountID)
}

// The mode/service account pair is validated on its merged value.
func TestProjectSettings_DefaultGCPIdentity_ValidatesMergedPair(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)
	sa := newSettingsTestSA(t, s, project.ID, "sa-merged")
	put := func(body string) int {
		t.Helper()
		return doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
			json.RawMessage(body)).Code
	}

	// Storing the service account first, then the mode alone: the mode is
	// checked against the stored service account and accepted.
	require.Equal(t, http.StatusOK, put(`{"defaultGCPIdentityServiceAccountID":"`+sa.ID+`"}`))
	require.Equal(t, http.StatusOK, put(`{"defaultGCPIdentityMode":"assign"}`))

	// Clearing only the service account would leave assign with no
	// service account, which is refused.
	assert.Equal(t, http.StatusBadRequest, put(`{"defaultGCPIdentityServiceAccountID":""}`))

	// Clearing both together is allowed.
	assert.Equal(t, http.StatusOK, put(`{"defaultGCPIdentityMode":"","defaultGCPIdentityServiceAccountID":""}`))
}

// A stored service account that has gone unverified since it was saved does
// not block a partial PUT that leaves the identity fields out.
func TestProjectSettings_PartialPutDoesNotRevalidateStoredIdentity(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)
	sa := newSettingsTestSA(t, s, project.ID, "sa-stale")

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		hubclient.ProjectSettings{DefaultGCPIdentityMode: "assign", DefaultGCPIdentityServiceAccountID: sa.ID})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	sa.Verified = false
	sa.VerificationStatus = ""
	require.NoError(t, s.UpdateGCPServiceAccount(t.Context(), sa))

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"defaultTemplate":"tmpl"}`))
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var got hubclient.ProjectSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, "tmpl", got.DefaultTemplate)
	assert.Equal(t, sa.ID, got.DefaultGCPIdentityServiceAccountID)

	// Re-sending the identity does re-validate it.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"defaultGCPIdentityMode":"assign"}`))
	assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
}

// Moving the mode away from assign, or clearing it, must not be blocked by a
// stored service account that has gone unverified since it was saved: the
// account no longer applies once the mode is not assign.
func TestProjectSettings_ModeOnlyPutSkipsStaleStoredSA(t *testing.T) {
	// block, not passthrough: saving a passthrough default needs an
	// embedded broker and the setter's passthrough authority, which this
	// server does not have.
	for _, mode := range []string{"block", ""} {
		t.Run("mode="+mode, func(t *testing.T) {
			srv, s := testServer(t)
			project := createTestProjectForSettings(t, s)
			sa := newSettingsTestSA(t, s, project.ID, "sa-mode-only")

			rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
				hubclient.ProjectSettings{DefaultGCPIdentityMode: "assign", DefaultGCPIdentityServiceAccountID: sa.ID})
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

			sa.Verified = false
			sa.VerificationStatus = ""
			require.NoError(t, s.UpdateGCPServiceAccount(t.Context(), sa))

			rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
				json.RawMessage(`{"defaultGCPIdentityMode":"`+mode+`"}`))
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

			var got hubclient.ProjectSettings
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
			assert.Equal(t, mode, got.DefaultGCPIdentityMode)
		})
	}
}

func TestProjectSettings_RevisionAndExpectedRevision(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)
	path := "/api/v1/projects/" + project.ID + "/settings"

	type settingsResp struct {
		hubclient.ProjectSettings
		Revision int64 `json:"revision"`
	}

	doGet := func() settingsResp {
		t.Helper()
		rec := doRequest(t, srv, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var got settingsResp
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
		return got
	}

	assertConflict := func(rec *httptest.ResponseRecorder, wantExpected, wantCurrent int64) {
		t.Helper()
		require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Conflicted []struct {
						Section          string `json:"section"`
						ExpectedRevision int64  `json:"expected_revision"`
						CurrentRevision  int64  `json:"current_revision"`
					} `json:"conflicted"`
				} `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body: %s", rec.Body.String())
		assert.Equal(t, ErrCodeRevisionConflict, env.Error.Code)
		require.Len(t, env.Error.Details.Conflicted, 1)
		c := env.Error.Details.Conflicted[0]
		assert.Equal(t, "project_settings", c.Section)
		assert.Equal(t, wantExpected, c.ExpectedRevision)
		assert.Equal(t, wantCurrent, c.CurrentRevision)
	}

	// 1. Fresh project starts at revision 1.
	got := doGet()
	assert.Equal(t, int64(1), got.Revision)

	// 2. PUT with matching expected_revision succeeds and increments to 2.
	rec := doRequest(t, srv, http.MethodPut, path, json.RawMessage(`{"defaultTemplate":"tmpl-1","expected_revision":1}`))
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var putResp settingsResp
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&putResp))
	assert.Equal(t, int64(2), putResp.Revision)
	assert.Equal(t, "tmpl-1", putResp.DefaultTemplate)
	assert.Equal(t, int64(2), doGet().Revision)

	// 3. PUT with stale expected_revision returns 409 revision_conflict and
	//    leaves stored settings untouched.
	rec = doRequest(t, srv, http.MethodPut, path, json.RawMessage(`{"defaultTemplate":"tmpl-stale","expected_revision":1}`))
	assertConflict(rec, 1, 2)
	got = doGet()
	assert.Equal(t, int64(2), got.Revision)
	assert.Equal(t, "tmpl-1", got.DefaultTemplate)

	// 4. Negative expected_revision returns 409 revision_conflict.
	rec = doRequest(t, srv, http.MethodPut, path, json.RawMessage(`{"defaultTemplate":"tmpl-neg","expected_revision":-1}`))
	assertConflict(rec, -1, 2)

	// 5. PUT without expected_revision preserves backwards-compatible behavior
	//    and increments revision to 3.
	rec = doRequest(t, srv, http.MethodPut, path, json.RawMessage(`{"defaultTemplate":"tmpl-2"}`))
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&putResp))
	assert.Equal(t, int64(3), putResp.Revision)
	assert.Equal(t, "tmpl-2", putResp.DefaultTemplate)

	// 6. A client holding revision 2 now gets 409 revision_conflict (current 3).
	rec = doRequest(t, srv, http.MethodPut, path, json.RawMessage(`{"defaultTemplate":"tmpl-3","expected_revision":2}`))
	assertConflict(rec, 2, 3)

	// 7. Invalid expected_revision type returns 400.
	rec = doRequest(t, srv, http.MethodPut, path, json.RawMessage(`{"defaultTemplate":"tmpl-4","expected_revision":"bad"}`))
	assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
}

func assertDefaultHarnessConfig422(t *testing.T, code int, rawBody, field, rejectedValue string) {
	t.Helper()
	require.Equal(t, http.StatusUnprocessableEntity, code, "value %q: %s", rejectedValue, rawBody)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(rawBody), &body), "value %q: %s", rejectedValue, rawBody)
	errObj, _ := body["error"].(map[string]any)
	require.NotNil(t, errObj, "value %q: structured error expected, got %v", rejectedValue, body)
	assert.Equal(t, ErrCodeValidationError, errObj["code"], "value %q", rejectedValue)
	msg, _ := errObj["message"].(string)
	assert.Contains(t, msg, field, "value %q: message should name field", rejectedValue)
	assert.Contains(t, msg, harnessConfigNameRefusal, "value %q", rejectedValue)
	if len(rejectedValue) > 2 {
		assert.NotContains(t, rawBody, rejectedValue, "value %q: refusal must not echo rejected value", rejectedValue)
	}
	details, _ := errObj["details"].(map[string]any)
	require.NotNil(t, details, "value %q: details expected", rejectedValue)
	assert.Equal(t, field, details["field"], "value %q", rejectedValue)
	errs, _ := details["errors"].([]any)
	require.Len(t, errs, 1, "value %q", rejectedValue)
	first, _ := errs[0].(map[string]any)
	assert.Equal(t, field, first["field"], "value %q", rejectedValue)
}

func TestProjectSettings_DefaultHarnessConfig_UnusableRefused(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	// Seed a valid stored value that refused PUTs must leave untouched.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		map[string]any{"defaultHarnessConfig": "claude-default"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	badCases := map[string]string{
		"multi-component": "a/b",
		"nested path":     "foo/bar/baz",
		"traversal":       "../x",
		"deep traversal":  "../../outside",
		"parent dir":      "..",
		"current dir":     ".",
		"inner traversal": "a/../b",
		"empty segment":   "a//b",
		"leading slash":   "/a",
		"trailing slash":  "a/",
		"root slash":      "/",
		"backslash":       `a\b`,
		"remote rclone":   ":local:/srv/outside",
		"remote uri":      "https://example.com/hc",
		"nul byte":        "claude\x00evil",
	}

	for label, bad := range badCases {
		t.Run(label, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", map[string]any{
				"defaultHarnessConfig": bad,
				"defaultModel":         "model-should-not-save",
			})
			assertDefaultHarnessConfig422(t, rec.Code, rec.Body.String(), projectSettingsFieldHarnessConfig, bad)
		})
	}

	stored, err := s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, "claude-default", stored.Annotations[projectSettingDefaultHarnessConfig], "refused PUTs must not overwrite stored value")
	assert.NotContains(t, stored.Annotations, projectSettingDefaultModel, "refused PUTs must not write sibling fields")
}

func TestProjectSettings_DefaultHarnessConfig_ValidAndClear(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	for _, name := range []string{"claude", "Hc_Custom.v2"} {
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
			map[string]any{"defaultHarnessConfig": name})
		require.Equal(t, http.StatusOK, rec.Code, "name %q: %s", name, rec.Body.String())
		stored, err := s.GetProject(t.Context(), project.ID)
		require.NoError(t, err)
		assert.Equal(t, name, stored.Annotations[projectSettingDefaultHarnessConfig])
	}

	// JSON null keeps the stored value.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"defaultHarnessConfig":null}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err := s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, "Hc_Custom.v2", stored.Annotations[projectSettingDefaultHarnessConfig])

	// Empty string clears the annotation.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"defaultHarnessConfig":""}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err = s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.NotContains(t, stored.Annotations, projectSettingDefaultHarnessConfig)
}

func TestProjectSettings_DefaultHarnessConfig_StoredBadValue(t *testing.T) {
	srv, s := testServer(t)
	project := createTestProjectForSettings(t, s)

	const legacyBad = "../../outside"
	project.Annotations = map[string]string{projectSettingDefaultHarnessConfig: legacyBad}
	require.NoError(t, s.UpdateProject(t.Context(), project))

	// Unrelated partial PUT omitting defaultHarnessConfig succeeds and keeps the stored value.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		map[string]any{"defaultModel": "model-y"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err := s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, "model-y", stored.Annotations[projectSettingDefaultModel])
	assert.Equal(t, legacyBad, stored.Annotations[projectSettingDefaultHarnessConfig], "existing bad value is preserved, not migrated or deleted")

	// PUT sending defaultHarnessConfig: null also leaves it unchanged and succeeds.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"defaultHarnessConfig":null,"defaultModel":"model-z"}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err = s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, "model-z", stored.Annotations[projectSettingDefaultModel])
	assert.Equal(t, legacyBad, stored.Annotations[projectSettingDefaultHarnessConfig])

	// PUT explicitly sending the bad value unchanged is refused with 422 naming the field.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		map[string]any{"defaultHarnessConfig": legacyBad, "defaultModel": "model-w"})
	assertDefaultHarnessConfig422(t, rec.Code, rec.Body.String(), projectSettingsFieldHarnessConfig, legacyBad)
	stored, err = s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, "model-z", stored.Annotations[projectSettingDefaultModel])

	// Clearing the stored bad value with "" succeeds.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings",
		json.RawMessage(`{"defaultHarnessConfig":""}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err = s.GetProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.NotContains(t, stored.Annotations, projectSettingDefaultHarnessConfig)
}

func TestProjectBundleImport_DefaultHarnessConfig_UnusableRefused(t *testing.T) {
	srv := &Server{}

	plan := &projecttransfer.ImportPlan{
		Settings: map[string]any{"defaultHarnessConfig": "../evil"},
	}
	_ = srv.validateAndPrepareImportedSettings(plan)
	require.Len(t, plan.Violations, 1)
	assert.Equal(t, "setting/defaultHarnessConfig", plan.Violations[0].ItemID)
	assert.Equal(t, ErrCodeValidationError, plan.Violations[0].Code)
	assert.Contains(t, plan.Violations[0].Message, projectSettingsFieldHarnessConfig)
	assert.NotContains(t, plan.Violations[0].Message, "../evil")

	for _, okVal := range []string{"claude", ""} {
		okPlan := &projecttransfer.ImportPlan{
			Settings: map[string]any{"defaultHarnessConfig": okVal},
		}
		got := srv.validateAndPrepareImportedSettings(okPlan)
		require.NotNil(t, got)
		assert.Empty(t, okPlan.Violations, "value %q should be allowed", okVal)
		assert.Equal(t, okVal, got.DefaultHarnessConfig)
	}
}
