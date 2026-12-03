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
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupProfileWarningGlobalDir creates an isolated HOME with a versioned
// global settings file containing activeProfile and the given file profiles.
func setupProfileWarningGlobalDir(t *testing.T, activeProfile string, fileProfiles ...string) string {
	t.Helper()
	old := config.GetGlobalSettingsOverlay()
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(old) })
	config.SetGlobalSettingsOverlay(nil)

	home := t.TempDir()
	t.Setenv("HOME", home)
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(home))
	t.Cleanup(func() { _ = os.Chdir(wd) })

	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	var b strings.Builder
	b.WriteString("schema_version: \"1\"\nactive_profile: " + activeProfile + "\n")
	if len(fileProfiles) > 0 {
		b.WriteString("profiles:\n")
		for _, p := range fileProfiles {
			b.WriteString("  " + p + ":\n    runtime: docker\n")
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(b.String()), 0o644))
	return globalDir
}

func captureProfileWarningLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	fn()
	return buf.String()
}

func seedProfileWarningAgent(t *testing.T, s store.Store, projectID, brokerID, slug, profile string) *store.Agent {
	t.Helper()
	a := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            slug,
		Name:            slug,
		ProjectID:       projectID,
		RuntimeBrokerID: brokerID,
		AppliedConfig:   &store.AgentAppliedConfig{Profile: profile},
	}
	require.NoError(t, s.CreateAgent(context.Background(), a))
	return a
}

func TestProfileCatalogWarnings_Startup(t *testing.T) {
	t.Run("warns on missing active_profile, project activeProfile, and agent saved profiles excluding deleted agents", func(t *testing.T) {
		globalDir := setupProfileWarningGlobalDir(t, "custom-active", "custom-active", "custom-saved", "custom-proj", "deleted-only")
		srv, s := testServer(t)
		ctx := context.Background()

		broker := &store.RuntimeBroker{ID: testColocatedBrokerID, Name: "co-located", Slug: "co-located"}
		require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

		proj := &store.Project{
			ID:          uuid.NewString(),
			Slug:        "proj-warn-1",
			Name:        "Proj Warn 1",
			Annotations: map[string]string{projectSettingActiveProfile: "custom-proj"},
		}
		require.NoError(t, s.CreateProject(ctx, proj))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  proj.ID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			LocalPath:  t.TempDir(),
		}))

		// Two non-deleted agents using custom-saved.
		seedProfileWarningAgent(t, s, proj.ID, broker.ID, "a1", "custom-saved")
		seedProfileWarningAgent(t, s, proj.ID, broker.ID, "a2", "custom-saved")
		// One non-deleted agent with no saved profile (dispatches on active_profile).
		seedProfileWarningAgent(t, s, proj.ID, broker.ID, "a3", "")
		// One deleted agent using deleted-only: must NOT be counted or warned.
		delAgent := seedProfileWarningAgent(t, s, proj.ID, broker.ID, "a-del", "deleted-only")
		require.NoError(t, s.DeleteAgent(ctx, delAgent.ID))

		overlay := config.NewSettingsOverlay()
		overlay.Update(nil, map[string]config.V1ProfileConfig{
			"gke":       {Runtime: "docker"},
			"local-nfs": {Runtime: "docker"},
		}, nil)

		logs := captureProfileWarningLogs(t, func() {
			srv.EnableProfileReferences(ctx, overlay, broker.ID, globalDir)
		})

		assert.Contains(t, logs, "trigger=startup")
		assert.Contains(t, logs, "kind=agent_saved_profile")
		assert.Contains(t, logs, "profile=custom-saved")
		assert.Contains(t, logs, "agents=2")
		assert.Contains(t, logs, "source=file")

		assert.Contains(t, logs, "kind=active_profile ")
		assert.Contains(t, logs, "active_profile=custom-active")

		assert.Contains(t, logs, "kind=project_active_profile")
		assert.Contains(t, logs, "project="+proj.ID)
		assert.Contains(t, logs, "profile=custom-proj")

		assert.NotContains(t, logs, "deleted-only")
	})

	t.Run("single stored profile resolves file active_profile without active_profile warning", func(t *testing.T) {
		globalDir := setupProfileWarningGlobalDir(t, "custom-active", "custom-active")
		srv, s := testServer(t)
		ctx := context.Background()

		broker := &store.RuntimeBroker{ID: testColocatedBrokerID, Name: "co-located", Slug: "co-located"}
		require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

		overlay := config.NewSettingsOverlay()
		overlay.Update(nil, map[string]config.V1ProfileConfig{
			"gke": {Runtime: "docker"},
		}, nil)

		logs := captureProfileWarningLogs(t, func() {
			srv.EnableProfileReferences(ctx, overlay, broker.ID, globalDir)
		})

		assert.NotContains(t, logs, "kind=active_profile ")
		assert.NotContains(t, logs, "kind=agent_saved_profile")
	})

	t.Run("empty stored profiles emits no missing-profile warnings", func(t *testing.T) {
		globalDir := setupProfileWarningGlobalDir(t, "custom-active", "custom-active", "custom-saved")
		srv, s := testServer(t)
		ctx := context.Background()

		broker := &store.RuntimeBroker{ID: testColocatedBrokerID, Name: "co-located", Slug: "co-located"}
		require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
		proj := &store.Project{ID: uuid.NewString(), Slug: "proj-empty-1", Name: "Proj Empty"}
		require.NoError(t, s.CreateProject(ctx, proj))
		seedProfileWarningAgent(t, s, proj.ID, broker.ID, "a1", "custom-saved")

		overlay := config.NewSettingsOverlay()
		overlay.Update(nil, map[string]config.V1ProfileConfig{}, nil)

		logs := captureProfileWarningLogs(t, func() {
			srv.EnableProfileReferences(ctx, overlay, broker.ID, globalDir)
		})

		assert.NotContains(t, logs, "kind=active_profile ")
		assert.NotContains(t, logs, "kind=agent_saved_profile")
	})
}

func TestProfileCatalogWarnings_SaveTime(t *testing.T) {
	t.Run("saving stored profiles warns on missing saved profiles and active_profile", func(t *testing.T) {
		globalDir := setupProfileWarningGlobalDir(t, "custom-active", "custom-active", "custom-saved")
		_, st := testServer(t)
		srv, _, ops := newTestDBServerWithStore(t, st)
		ctx := context.Background()

		broker := &store.RuntimeBroker{ID: testColocatedBrokerID, Name: "co-located", Slug: "co-located"}
		require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
		proj := &store.Project{ID: uuid.NewString(), Slug: "proj-save-1", Name: "Proj Save"}
		require.NoError(t, st.CreateProject(ctx, proj))
		require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  proj.ID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			LocalPath:  t.TempDir(),
		}))
		seedProfileWarningAgent(t, st, proj.ID, broker.ID, "s1", "custom-saved")
		seedProfileWarningAgent(t, st, proj.ID, broker.ID, "s2", "custom-saved")
		seedProfileWarningAgent(t, st, proj.ID, broker.ID, "s3", "custom-saved")

		overlay := config.NewSettingsOverlay()
		srv.EnableProfileReferences(ctx, overlay, broker.ID, globalDir)

		body := `{"profiles":{"gke":{"runtime":"docker"},"local-nfs":{"runtime":"docker"}}}`
		var rrCode int
		var rrBody string
		logs := captureProfileWarningLogs(t, func() {
			rr := putServerConfigDB(t, srv, ops, body)
			rrCode = rr.Code
			rrBody = rr.Body.String()
		})
		require.Equal(t, http.StatusOK, rrCode, rrBody)

		assert.Contains(t, logs, "trigger=save")
		assert.Contains(t, logs, "kind=agent_saved_profile")
		assert.Contains(t, logs, "profile=custom-saved")
		assert.Contains(t, logs, "agents=3")
		assert.Contains(t, logs, "source=file")
		assert.Contains(t, logs, "kind=active_profile ")
		assert.Contains(t, logs, "active_profile=custom-active")

		var resp struct {
			Warnings []string `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal([]byte(rrBody), &resp))
		joined := strings.Join(resp.Warnings, "\n")
		assert.Contains(t, joined, `"custom-saved"`)
		assert.Contains(t, joined, "3 agent(s)")
		assert.Contains(t, joined, `"custom-active"`)
	})

	t.Run("removing a previously stored profile reports source=stored", func(t *testing.T) {
		globalDir := setupProfileWarningGlobalDir(t, "gke", "gke")
		_, st := testServer(t)
		srv, _, ops := newTestDBServerWithStore(t, st)
		ctx := context.Background()

		broker := &store.RuntimeBroker{ID: testColocatedBrokerID, Name: "co-located", Slug: "co-located"}
		require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
		proj := &store.Project{ID: uuid.NewString(), Slug: "proj-save-2", Name: "Proj Save 2"}
		require.NoError(t, st.CreateProject(ctx, proj))
		seedProfileWarningAgent(t, st, proj.ID, broker.ID, "r1", "old-stored")

		overlay := config.NewSettingsOverlay()
		srv.EnableProfileReferences(ctx, overlay, broker.ID, globalDir)

		// First save includes old-stored and gke: no missing-profile warnings.
		rr1 := putServerConfigDB(t, srv, ops, `{"profiles":{"gke":{"runtime":"docker"},"old-stored":{"runtime":"docker"}}}`)
		require.Equal(t, http.StatusOK, rr1.Code, rr1.Body.String())

		// Second save removes old-stored while r1 still references it.
		var rr2Code int
		var rr2Body string
		logs := captureProfileWarningLogs(t, func() {
			rr2 := putServerConfigDB(t, srv, ops, `{"profiles":{"gke":{"runtime":"docker"},"local-nfs":{"runtime":"docker"}}}`)
			rr2Code = rr2.Code
			rr2Body = rr2.Body.String()
		})
		require.Equal(t, http.StatusOK, rr2Code, rr2Body)

		assert.Contains(t, logs, "trigger=save")
		assert.Contains(t, logs, "kind=agent_saved_profile")
		assert.Contains(t, logs, "profile=old-stored")
		assert.Contains(t, logs, "agents=1")
		assert.Contains(t, logs, "source=stored")
		assert.Contains(t, logs, "pre_existing=false")
	})

	t.Run("clearing stored profiles to empty emits no missing-profile warnings", func(t *testing.T) {
		globalDir := setupProfileWarningGlobalDir(t, "custom-active", "custom-active", "custom-saved")
		_, st := testServer(t)
		srv, _, ops := newTestDBServerWithStore(t, st)
		ctx := context.Background()

		broker := &store.RuntimeBroker{ID: testColocatedBrokerID, Name: "co-located", Slug: "co-located"}
		require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
		proj := &store.Project{ID: uuid.NewString(), Slug: "proj-save-3", Name: "Proj Save 3"}
		require.NoError(t, st.CreateProject(ctx, proj))
		seedProfileWarningAgent(t, st, proj.ID, broker.ID, "c1", "custom-saved")

		overlay := config.NewSettingsOverlay()
		srv.EnableProfileReferences(ctx, overlay, broker.ID, globalDir)

		rr1 := putServerConfigDB(t, srv, ops, `{"profiles":{"gke":{"runtime":"docker"},"local-nfs":{"runtime":"docker"}}}`)
		require.Equal(t, http.StatusOK, rr1.Code, rr1.Body.String())

		logs := captureProfileWarningLogs(t, func() {
			rr2 := putServerConfigDB(t, srv, ops, `{"profiles":{}}`)
			require.Equal(t, http.StatusOK, rr2.Code, rr2.Body.String())
		})
		assert.NotContains(t, logs, "kind=agent_saved_profile")
		assert.NotContains(t, logs, "kind=active_profile ")
	})

	t.Run("workstation PUT changing active_profile to a stored profile emits no active_profile warning", func(t *testing.T) {
		globalDir := setupProfileWarningGlobalDir(t, "custom-active", "custom-active")
		srv, st, ops := newSQLiteHubInMode(t, true, nil)
		ctx := context.Background()

		broker := &store.RuntimeBroker{ID: testColocatedBrokerID, Name: "co-located", Slug: "co-located"}
		require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
		proj := &store.Project{ID: uuid.NewString(), Slug: "proj-ws-1", Name: "Proj WS 1"}
		require.NoError(t, st.CreateProject(ctx, proj))
		require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  proj.ID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			LocalPath:  t.TempDir(),
		}))
		seedProfileWarningAgent(t, st, proj.ID, broker.ID, "ws1", "")

		overlay := config.NewSettingsOverlay()
		srv.EnableProfileReferences(ctx, overlay, broker.ID, globalDir)

		body := `{"active_profile":"gke","profiles":{"gke":{"runtime":"docker"},"local-nfs":{"runtime":"docker"}}}`
		var rrCode int
		var rrBody string
		logs := captureProfileWarningLogs(t, func() {
			rr := putServerConfigDB(t, srv, ops, body)
			rrCode = rr.Code
			rrBody = rr.Body.String()
		})
		require.Equal(t, http.StatusOK, rrCode, rrBody)

		assert.NotContains(t, logs, "kind=active_profile ")
		assert.NotContains(t, logs, "active_profile=custom-active")

		var resp struct {
			Warnings []string `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal([]byte(rrBody), &resp))
		assert.Empty(t, resp.Warnings)
	})

	t.Run("workstation PUT changing active_profile to a missing profile warns on the new active_profile", func(t *testing.T) {
		globalDir := setupProfileWarningGlobalDir(t, "gke", "gke")
		srv, st, ops := newSQLiteHubInMode(t, true, nil)
		ctx := context.Background()

		broker := &store.RuntimeBroker{ID: testColocatedBrokerID, Name: "co-located", Slug: "co-located"}
		require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
		proj := &store.Project{ID: uuid.NewString(), Slug: "proj-ws-2", Name: "Proj WS 2"}
		require.NoError(t, st.CreateProject(ctx, proj))
		require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  proj.ID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			LocalPath:  t.TempDir(),
		}))
		seedProfileWarningAgent(t, st, proj.ID, broker.ID, "ws2", "")

		overlay := config.NewSettingsOverlay()
		srv.EnableProfileReferences(ctx, overlay, broker.ID, globalDir)

		body := `{"active_profile":"missing-new","profiles":{"gke":{"runtime":"docker"},"local-nfs":{"runtime":"docker"}}}`
		var rrCode int
		var rrBody string
		logs := captureProfileWarningLogs(t, func() {
			rr := putServerConfigDB(t, srv, ops, body)
			rrCode = rr.Code
			rrBody = rr.Body.String()
		})
		require.Equal(t, http.StatusOK, rrCode, rrBody)

		assert.Contains(t, logs, "trigger=save")
		assert.Contains(t, logs, "kind=active_profile ")
		assert.Contains(t, logs, "active_profile=missing-new")
		assert.Contains(t, logs, "agents=1")

		var resp struct {
			Warnings []string `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal([]byte(rrBody), &resp))
		joined := strings.Join(resp.Warnings, "\n")
		assert.Contains(t, joined, `"missing-new"`)
		assert.Contains(t, joined, "1 agent(s)")
	})
}
