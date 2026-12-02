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

//go:build !no_sqlite && unix

package e2e

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker/harvest"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

type e2eBrokerManager struct {
	agent.Manager
	listAgents []api.AgentInfo
	homeByName map[string]string
}

func (m *e2eBrokerManager) StopTarget(context.Context, scionrt.RunRef) error {
	return nil
}
func (m *e2eBrokerManager) DeleteTarget(_ context.Context, name, _ string, _ scionrt.RunRef, deleteFiles bool, _ string, _ bool) (bool, error) {
	if deleteFiles {
		if home, ok := m.homeByName[name]; ok && home != "" {
			_ = os.RemoveAll(home)
		}
	}
	return false, nil
}
func (m *e2eBrokerManager) List(context.Context, map[string]string) ([]api.AgentInfo, error) {
	return m.listAgents, nil
}

// TestCustodyHold_EndToEnd exercises P6.2 H5 end-to-end across a real Hub and
// real Runtime Broker (deleteAgentFenced):
//  1. Hub refuses broker trajectory uploads -> delete is held (202, state=held)
//     with agent files intact on disk.
//  2. Clear upload failure -> retry deletes the agent, ships pending trajectory
//     bytes to Hub, and removes files.
//  3. Second agent held -> privileged force delete removes agent and writes
//     MutationAudit + terminal trajectory_harvests gap row.
func TestCustodyHold_EndToEnd(t *testing.T) {
	ctx := context.Background()
	entClient := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(entClient)

	cur := experiments.Default()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture || e.Name == experiments.TokenomicsUsageLedger {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)

	const devToken = "scion_dev_e2e_custody_hold_token"
	hubSrv, err := hub.New(hub.ServerConfig{
		HubID:               "hub-e2e-hold",
		DevAuthToken:        devToken,
		SharedSigningSecret: "test-e2e-custody-hold-secret-32b",
		BrokerAuthConfig:    hub.DefaultBrokerAuthConfig(),
		Experiments:         reg,
	}, st)
	require.NoError(t, err)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	hubSrv.SetStorage(loc)
	hubSrv.SetDispatcher(hub.NewHTTPAgentDispatcher(st, false, slog.Default()))

	// Wrap Hub HTTP handler so we can toggle simulated transient upload refusal.
	var refuseUploads atomic.Bool
	refuseUploads.Store(true)
	hubHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuseUploads.Load() && strings.Contains(r.URL.Path, "/trajectory/segments:prepare") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"simulated transient hub upload failure"}}`))
			return
		}
		hubSrv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(hubHTTP.Close)

	brokerID := api.NewUUID()
	brokerKey := []byte("test-broker-hold-hmac-key-0123456789")
	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "e2e-hold-proj",
		Slug: "e2e-hold-proj",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	// Create two agents with real baselined shipper state and unshipped bytes.
	t.Setenv("HOME", t.TempDir())
	projRoot := t.TempDir()
	projScionDir := filepath.Join(projRoot, ".scion")
	require.NoError(t, os.MkdirAll(projScionDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(projScionDir, "project-id"),
		[]byte(proj.ID+"\n"),
		0o600,
	))

	setupAgent := func(slug string) (*store.Agent, string, string) {
		agID := api.NewUUID()
		runID := "run-" + api.NewUUID()
		agDir, err := config.AgentDirForProject(projScionDir, slug, true, proj.ID)
		require.NoError(t, err)
		homeDir := filepath.Join(agDir, "home")
		sessPath := filepath.Join(homeDir, ".claude", "projects", "demo", "session.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(sessPath), 0o755))
		require.NoError(t, os.WriteFile(sessPath, []byte("{\"turn\":0,\"pre\":true}\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(agDir, "scion-agent.json"), []byte(`{"harness":"claude"}`), 0o600))

		sh, err := shipper.New(shipper.Config{HomeDir: homeDir, RunID: runID, Harness: "claude"})
		require.NoError(t, err)
		_, err = sh.Baseline(ctx)
		require.NoError(t, err)
		appendFile(t, sessPath, "{\"turn\":1,\"text\":\"must-be-harvested\"}\n")

		ag := &store.Agent{
			ID:              agID,
			Slug:            slug,
			Name:            slug,
			ProjectID:       proj.ID,
			RuntimeBrokerID: brokerID,
			RunID:           runID,
			Phase:           string(state.PhaseRunning),
			OwnerID:         hub.DevUserID,
			CreatedBy:       hub.DevUserID,
			Template:        "developer",
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
		_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
			RunID:     runID,
			HubID:     hubSrv.HubID(),
			ProjectID: proj.ID,
			AgentID:   ag.ID,
			AgentSlug: ag.Slug,
			Harness:   "claude",
			Template:  "developer",
		})
		require.NoError(t, err)
		return ag, homeDir, sessPath
	}

	ag1, home1, sess1 := setupAgent("hold-e2e-1")
	ag2, home2, sess2 := setupAgent("hold-e2e-2")

	// Stand up real Runtime Broker HTTP server wired to the real Hub.
	rt := scionrt.NewDockerRuntime()
	mgr := &e2eBrokerManager{
		Manager: agent.NewManager(rt),
		listAgents: []api.AgentInfo{
			{Name: ag1.Slug, ContainerID: "c1", ProjectID: proj.ID, ProjectPath: projScionDir, RunID: ag1.RunID, Labels: map[string]string{api.LabelAgentID: ag1.ID}},
			{Name: ag2.Slug, ContainerID: "c2", ProjectID: proj.ID, ProjectPath: projScionDir, RunID: ag2.RunID, Labels: map[string]string{api.LabelAgentID: ag2.ID}},
		},
		homeByName: map[string]string{
			ag1.Slug: home1,
			ag2.Slug: home2,
		},
	}
	brokerSrv := runtimebroker.New(runtimebroker.ServerConfig{BrokerID: brokerID}, mgr, rt, config.RuntimeBuildRecord{})
	hc, err := hubclient.New(hubHTTP.URL, hubclient.WithHMACAuth(brokerID, brokerKey))
	require.NoError(t, err)
	bhc := hc.(hubclient.BrokerHarvestClient)
	brokerSrv.SetHarvestEngine(harvest.New(harvest.Config{
		Hub:   harvest.NewHubClientAdapter(bhc, brokerID),
		HubID: hubSrv.HubID(),
	}))
	brokerHTTP := httptest.NewServer(brokerSrv.Handler())
	t.Cleanup(brokerHTTP.Close)

	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:            brokerID,
		Name:          "e2e-hold-broker",
		Slug:          "e2e-hold-broker",
		Endpoint:      brokerHTTP.URL,
		Status:        store.BrokerStatusOnline,
		LastHeartbeat: time.Now().UTC(),
		Capabilities:  &store.BrokerCapabilities{CaptureHold: true},
	}))
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: brokerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now().UTC(),
		Status:    store.BrokerSecretStatusActive,
	}))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   brokerID,
		BrokerName: "e2e-hold-broker",
		LocalPath:  projScionDir,
		Status:     store.BrokerStatusOnline,
	}))

	// 1. Delete ag1 while Hub refuses uploads -> 202 held, files intact on disk!
	req1, err := http.NewRequest(http.MethodDelete, hubHTTP.URL+"/api/v1/agents/"+ag1.ID, nil)
	require.NoError(t, err)
	req1.Header.Set("Authorization", "Bearer "+devToken)
	resp1, err := http.DefaultClient.Do(req1)
	require.NoError(t, err)
	defer func() { _ = resp1.Body.Close() }()
	require.Equal(t, http.StatusAccepted, resp1.StatusCode)

	var body1 struct {
		Deletion *store.DeletionInfo `json:"deletion"`
	}
	require.NoError(t, json.NewDecoder(resp1.Body).Decode(&body1))
	require.NotNil(t, body1.Deletion)
	assert.Equal(t, store.DeletionStateHeld, body1.Deletion.State)
	assert.Equal(t, store.DeletionCodeCapturePending, body1.Deletion.Code)
	_, err = os.Stat(sess1)
	require.NoError(t, err, "agent 1 files must remain intact while held")

	// 2. Clear upload failure -> retry delete -> harvests bytes and removes agent + files.
	refuseUploads.Store(false)
	req1Retry, err := http.NewRequest(http.MethodDelete, hubHTTP.URL+"/api/v1/agents/"+ag1.ID, nil)
	require.NoError(t, err)
	req1Retry.Header.Set("Authorization", "Bearer "+devToken)
	resp1Retry, err := http.DefaultClient.Do(req1Retry)
	require.NoError(t, err)
	defer func() { _ = resp1Retry.Body.Close() }()
	require.Equal(t, http.StatusNoContent, resp1Retry.StatusCode)

	_, err = st.GetAgent(ctx, ag1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "agent 1 should be deleted after retry")
	_, err = os.Stat(home1)
	assert.True(t, os.IsNotExist(err), "agent 1 files should be removed after successful harvest")

	segs, err := entClient.TrajectorySegment.Query().All(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, segs, "harvested segment should be committed in Hub DB")

	// 3. Hold ag2, then force-delete with permission -> succeeds and writes gap row.
	refuseUploads.Store(true)
	req2, err := http.NewRequest(http.MethodDelete, hubHTTP.URL+"/api/v1/agents/"+ag2.ID, nil)
	require.NoError(t, err)
	req2.Header.Set("Authorization", "Bearer "+devToken)
	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	defer func() { _ = resp2.Body.Close() }()
	require.Equal(t, http.StatusAccepted, resp2.StatusCode)
	_, err = os.Stat(sess2)
	require.NoError(t, err, "agent 2 files must remain intact while held")

	req2Force, err := http.NewRequest(http.MethodDelete, hubHTTP.URL+"/api/v1/agents/"+ag2.ID+"?force=true", nil)
	require.NoError(t, err)
	req2Force.Header.Set("Authorization", "Bearer "+devToken)
	resp2Force, err := http.DefaultClient.Do(req2Force)
	require.NoError(t, err)
	defer func() { _ = resp2Force.Body.Close() }()
	require.Equal(t, http.StatusNoContent, resp2Force.StatusCode)

	_, err = st.GetAgent(ctx, ag2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	gap, err := st.LatestTrajectoryHarvest(ctx, ag2.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeForced, gap.Outcome)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestTrajectorySkipped, gap.Trajectory)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestUsageSkipped, gap.Usage)
	assert.Greater(t, gap.PendingBytes, int64(0))
}
