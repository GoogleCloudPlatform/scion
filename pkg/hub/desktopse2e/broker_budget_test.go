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

package desktopse2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestComponent_RealHubServer_BrokerBudgetAdmissionDrainAndRestart drives
// the shared broker budget (ptone/scion#12807) through the real hub: the
// budget and the operator drain are written through the broker settings
// API, desktop placement is charged against the ledger the server wires,
// and a restarted server reconciles the ledger before admitting.
func TestComponent_RealHubServer_BrokerBudgetAdmissionDrainAndRestart(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{"overrides": map[string]bool{
		experiments.Desktops:             true,
		experiments.DesktopsBrokerBudget: true,
	}})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID: uuid.NewString(), Name: "real-hub-budget", Slug: "real-hub-budget",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	broker := &store.RuntimeBroker{
		ID: uuid.NewString(), Name: "mixed-linux", Slug: "mixed-linux", Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops, store.BrokerWorkloadAgents},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops, store.BrokerWorkloadAgents},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: proj.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))

	newServer := func(t *testing.T) (*httptest.Server, *hub.ServerConfig, *desktop.BrokerDesktopManager) {
		t.Helper()
		adapter := desktops.NewLocalBrokerAdapter()
		mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
			BrokerID: broker.ID, TargetID: "linux:" + broker.ID,
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
			MaxDesktops:        10,
			SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
				return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
			},
		})
		adapter.RegisterBroker(broker.ID, mgr)
		cfg := hub.DefaultServerConfig()
		cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
		cfg.Debug = true
		cfg.DesktopBrokerAdapter = adapter
		srv, err := hub.New(cfg, st)
		require.NoError(t, err)
		ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
		_, err = ops.Refresh(ctx)
		require.NoError(t, err)
		srv.SetOperationalSettings(ops)
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
		httpSrv := httptest.NewServer(srv.Handler())
		t.Cleanup(httpSrv.Close)
		return httpSrv, &cfg, mgr
	}
	do := func(t *testing.T, httpSrv *httptest.Server, cfg *hub.ServerConfig, method, path string, body any) (int, map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		if cr, ok := body.(desktops.CreateDesktopRequest); ok && cr.RequestID == "" {
			cr.RequestID = newRequestID()
			body = cr
		}
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, err := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+cfg.DevAuthToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	errCode := func(out map[string]any) string {
		e, _ := out["error"].(map[string]any)
		code, _ := e["code"].(string)
		return code
	}
	settingsPath := "/api/v1/runtime-brokers/" + broker.ID + "/settings"
	desktopsPath := "/api/v1/projects/" + proj.ID + "/desktops"
	budgetDoc := map[string]any{
		"allocatableCpuMillis": 2000, "allocatableMemoryMib": 4096,
		"agentDefaultCpuMillis": 500, "agentDefaultMemoryMib": 512, "maxDesktops": 10,
	}

	httpSrv, cfg, mgr := newServer(t)

	// No budget configured: unknown capacity, fail closed.
	code, out := do(t, httpSrv, cfg, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: "D0"})
	require.Equal(t, http.StatusServiceUnavailable, code, out)
	assert.Equal(t, "desktop_budget_unknown", errCode(out))

	// An invalid budget is refused at the settings API (400), never stored.
	code, out = do(t, httpSrv, cfg, http.MethodPatch, settingsPath, map[string]any{
		"settings": map[string]any{"desktopBudget": map[string]any{"allocatableCpuMillis": 2000}}, "expectedRevision": 0,
	})
	require.Equal(t, http.StatusBadRequest, code, out)

	code, out = do(t, httpSrv, cfg, http.MethodPatch, settingsPath, map[string]any{
		"settings": map[string]any{"desktopBudget": budgetDoc}, "expectedRevision": 0,
	})
	require.Equal(t, http.StatusOK, code, out)
	rev := int64(out["revision"].(float64))

	// Two default desktops fit; the third exceeds the pool (slots: 10).
	var ids []string
	for _, name := range []string{"D1", "D2"} {
		code, out = do(t, httpSrv, cfg, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: name})
		require.Equal(t, http.StatusCreated, code, out)
		ids = append(ids, out["id"].(string))
	}
	code, out = do(t, httpSrv, cfg, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: "D3"})
	require.Equal(t, http.StatusConflict, code, out)
	assert.Equal(t, "desktop_budget_exhausted", errCode(out))
	used, _, _ := mgr.CapacitySnapshot()
	assert.Equal(t, 2, used)

	// Operator drain through the settings API: new placement refused
	// (explicit broker_id too), the local gate follows, existing desktops
	// stay and can be deleted.
	code, out = do(t, httpSrv, cfg, http.MethodPatch, settingsPath, map[string]any{
		"settings": map[string]any{"desktopDrain": true}, "expectedRevision": rev,
	})
	require.Equal(t, http.StatusOK, code, out)
	rev = int64(out["revision"].(float64))
	assert.True(t, mgr.Draining())
	code, out = do(t, httpSrv, cfg, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: "D3", BrokerID: broker.ID})
	require.Equal(t, http.StatusServiceUnavailable, code, out)
	assert.Equal(t, "broker_draining", errCode(out))
	code, out = do(t, httpSrv, cfg, http.MethodDelete, "/api/v1/desktops/"+ids[0], nil)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, true, out["capacity_released"])

	// Drain lifted: the freed budget admits one more.
	code, out = do(t, httpSrv, cfg, http.MethodPatch, settingsPath, map[string]any{
		"settings": map[string]any{"desktopDrain": nil}, "expectedRevision": rev,
	})
	require.Equal(t, http.StatusOK, code, out)
	assert.False(t, mgr.Draining())
	code, out = do(t, httpSrv, cfg, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: "D3"})
	require.Equal(t, http.StatusCreated, code, out)
	ids = append(ids, out["id"].(string))

	// Budget removed through the settings API: nothing admits, the charges
	// stay; re-added, the broker is reconciled under the new revision and
	// is still full.
	code, out = do(t, httpSrv, cfg, http.MethodGet, settingsPath, nil)
	require.Equal(t, http.StatusOK, code, out)
	rev = int64(out["revision"].(float64))
	code, out = do(t, httpSrv, cfg, http.MethodPatch, settingsPath, map[string]any{
		"settings": map[string]any{"desktopBudget": nil}, "expectedRevision": rev,
	})
	require.Equal(t, http.StatusOK, code, out)
	rev = int64(out["revision"].(float64))
	code, out = do(t, httpSrv, cfg, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: "D4"})
	require.Equal(t, http.StatusServiceUnavailable, code, out)
	assert.Equal(t, "desktop_budget_unknown", errCode(out))
	code, out = do(t, httpSrv, cfg, http.MethodPatch, settingsPath, map[string]any{
		"settings": map[string]any{"desktopBudget": budgetDoc}, "expectedRevision": rev,
	})
	require.Equal(t, http.StatusOK, code, out)
	code, out = do(t, httpSrv, cfg, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: "D4"})
	require.Equal(t, http.StatusConflict, code, out)
	assert.Equal(t, "desktop_budget_exhausted", errCode(out))

	// Restart: the previous process released D2's capacity but died before
	// handing back its charge. The new server reconciles the broker before
	// its first admission (the startup pass runs only when the experiment
	// is already on, which it never is before SetOperationalSettings), so
	// the stale charge is released once and a desktop fits again; the
	// retried DELETE of D2 releases nothing more.
	_, err = st.MarkDesktopDeleting(ctx, ids[1], time.Now())
	require.NoError(t, err)
	_, newly, err := st.MarkDesktopCapacityReleased(ctx, ids[1])
	require.NoError(t, err)
	require.True(t, newly)
	httpSrv.Close()
	httpSrv2, cfg2, _ := newServer(t)
	code, out = do(t, httpSrv2, cfg2, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: "D4"})
	require.Equal(t, http.StatusCreated, code, out)
	code, out = do(t, httpSrv2, cfg2, http.MethodDelete, "/api/v1/desktops/"+ids[1], nil)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, true, out["already_deleted"])
	code, out = do(t, httpSrv2, cfg2, http.MethodPost, desktopsPath, desktops.CreateDesktopRequest{Name: "D5"})
	require.Equal(t, http.StatusConflict, code, out)
	assert.Equal(t, "desktop_budget_exhausted", errCode(out))
}
