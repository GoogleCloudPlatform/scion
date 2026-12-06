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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	appWireDigest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	appWireDigest2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// bindAppForWire replaces projectID's application binding with one at digest
// and applyState.
func bindAppForWire(t *testing.T, st store.Store, projectID, digest, applyState string) {
	t.Helper()
	ctx := context.Background()
	if err := st.DeleteProjectAppBinding(ctx, projectID); err != nil {
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	_, err := st.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID:  projectID,
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/demo",
		Commit:     "aaaa1111",
		Digest:     digest,
		Name:       "demo-app",
		Version:    "1.0.0",
		MountName:  "demo-app",
		PathOnPATH: true,
		ApplyState: applyState,
	})
	require.NoError(t, err)
}

func appSnapshotDigestOnWire(t *testing.T, body map[string]interface{}) (string, bool) {
	t.Helper()
	raw, ok := body["appSnapshot"]
	if !ok {
		return "", false
	}
	snap, ok := raw.(map[string]interface{})
	require.True(t, ok, "appSnapshot must be an object, got %T", raw)
	digest, _ := snap["digest"].(string)
	assert.Equal(t, "demo-app", snap["mountName"])
	return digest, true
}

// TestProjectApp_DispatchWireCarriesCurrentSnapshot drives create, start and
// restart through the real HTTP broker client against a recording broker and
// reads the JSON the broker receives: it carries the binding's current digest
// (re-resolved on every dispatch, with the agent's applied digest following),
// and carries no appSnapshot while project.applications is off.
func TestProjectApp_DispatchWireCarriesCurrentSnapshot(t *testing.T) {
	ctx := context.Background()
	d, agent, rb := newWireRecreationDispatcher(t, "")
	st := d.store

	broker, err := st.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	require.NoError(t, err)
	broker.Capabilities = &store.BrokerCapabilities{AppSnapshots: true}
	require.NoError(t, st.UpdateRuntimeBroker(ctx, broker))
	agent.OwnerID = DevUserID
	agent.Phase = string(state.PhaseCreated)
	require.NoError(t, st.CreateAgent(ctx, agent))

	enabled := true
	d.SetApplicationsEnabledProvider(func() bool { return enabled })
	bindAppForWire(t, st, agent.ProjectID, appWireDigest1, store.AppApplyStateOK)

	dispatch := map[string]func() error{
		"agents": func() error { _, err := d.DispatchAgentCreate(ctx, agent); return err },
		"start":  func() error { return d.DispatchAgentStart(ctx, agent, "", false) },
		"restart": func() error {
			return d.DispatchAgentRestart(ctx, agent)
		},
	}
	// The create request is recorded under the path's last segment.
	ops := []string{"agents", "start", "restart"}

	for _, op := range ops {
		require.NoError(t, dispatch[op](), op)
		digest, ok := appSnapshotDigestOnWire(t, rb.body(t, op))
		require.True(t, ok, "%s must carry appSnapshot", op)
		assert.Equal(t, appWireDigest1, digest, op)
		assert.Equal(t, appWireDigest1, agent.AppliedConfig.AppDigest, op)
	}

	// An upgrade between dispatches is picked up by the next start/restart and
	// recorded on the agent.
	bindAppForWire(t, st, agent.ProjectID, appWireDigest2, store.AppApplyStateOK)
	for _, op := range []string{"start", "restart"} {
		require.NoError(t, dispatch[op](), op)
		digest, ok := appSnapshotDigestOnWire(t, rb.body(t, op))
		require.True(t, ok, op)
		assert.Equal(t, appWireDigest2, digest, "%s must send the new digest", op)
		assert.Equal(t, appWireDigest2, agent.AppliedConfig.AppDigest, op)
		stored, err := st.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		require.NotNil(t, stored.AppliedConfig)
		assert.Equal(t, appWireDigest2, stored.AppliedConfig.AppDigest, "%s must persist the new digest", op)
	}

	// With the experiment off no snapshot is dispatched.
	enabled = false
	for _, op := range ops {
		require.NoError(t, dispatch[op](), op)
		_, ok := appSnapshotDigestOnWire(t, rb.body(t, op))
		assert.False(t, ok, "%s must not carry appSnapshot while project.applications is off", op)
	}
}

// TestProjectApp_IncompleteApplyRefusedByHandlers: with the binding's
// apply_state not ok, the real create, start and restart handlers answer the
// typed 409 app_apply_incomplete and never reach the broker.
func TestProjectApp_IncompleteApplyRefusedByHandlers(t *testing.T) {
	srv, st := testServer(t)
	enableAppsExperiments(t, srv)
	ctx := context.Background()

	project, broker := newEmptyPerAgentHandlerProject(t, st, "appapply", true)
	broker.Capabilities.AppSnapshots = true
	require.NoError(t, st.UpdateRuntimeBroker(ctx, broker))
	bindAppForWire(t, st, project.ID, appWireDigest1, store.AppApplyStateFailed)

	client := &mockRuntimeBrokerClient{}
	dispatcher := NewHTTPAgentDispatcherWithClient(st, client, false, slog.Default())
	dispatcher.SetApplicationsEnabledProvider(func() bool { return srv.applicationsEnabled() })
	srv.SetDispatcher(dispatcher)

	stopped := newQuotaTestAgent(t, st, broker, project, "app-start", state.PhaseStopped)
	running := newQuotaTestAgent(t, st, broker, project, "app-restart", state.PhaseRunning)

	for _, tc := range []struct {
		name, path string
		body       interface{}
	}{
		{"create", "/api/v1/agents", CreateAgentRequest{Name: "app-create", ProjectID: project.ID}},
		{"start", "/api/v1/agents/" + stopped.ID + "/start", nil},
		{"restart", "/api/v1/agents/" + running.ID + "/restart", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, tc.path, tc.body)
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			var resp struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, ErrCodeAppApplyIncomplete, resp.Error.Code)
			assert.False(t, client.createCalled || client.startCalled || client.restartCalled, "broker must not be called")
		})
	}
}
