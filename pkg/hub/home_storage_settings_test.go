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
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func nfsEligibleProjectStorage() *config.V1ProjectStorageConfig {
	return &config.V1ProjectStorageConfig{
		Backend: config.WorkspaceStorageBackendNFS,
		Homes:   config.HomeStorageBackendLocal,
		NFS: &config.V1NFSConfig{
			MountRoot:   "/mnt/nfs",
			SubPathRoot: "projects",
			Shares: []config.V1NFSShare{
				{
					ID:     "share-1",
					Server: "10.0.0.10",
					Export: "/export",
					PVName: "pvc-shared-homes",
				},
			},
		},
	}
}

func setupHomeStorageDBServer(t *testing.T, ps *config.V1ProjectStorageConfig, experimentOn bool) (*Server, *OperationalSettings) {
	t.Helper()
	srv, _ := testServer(t)
	srv.config.ProjectStorageConfig = ps
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(fmt.Sprintf(
		`{"overrides":{%q:%t}}`, experiments.K8sNFSHome, experimentOn,
	)))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	return srv, ops
}

func doAdminServerConfigReq(t *testing.T, srv *Server, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, "/api/v1/admin/server-config", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, "/api/v1/admin/server-config", nil)
	}
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestHomeStorage_AdminServerConfig_GetAndPut(t *testing.T) {
	t.Run("eligible hub with experiment on can get, set nfs, warn on >=90s, and clear", func(t *testing.T) {
		srv, ops := setupHomeStorageDBServer(t, nfsEligibleProjectStorage(), true)

		// GET reports eligible=true, experiment_enabled=true, and omits unset home_storage.
		rec := doAdminServerConfigReq(t, srv, http.MethodGet, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var getResp ServerConfigDBResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getResp))
		require.NotNil(t, getResp.ProjectStorageHomesEligibility)
		assert.True(t, getResp.ProjectStorageHomesEligibility.Eligible)
		assert.True(t, getResp.ProjectStorageHomesEligibility.ExperimentEnabled)
		assert.Nil(t, getResp.HomeStorage)

		// PUT sets homes=nfs with options that trigger the >=90s window warning.
		putBody := `{"home_storage":{"homes":"nfs","homes_options":{"leaf":"broker","stop_grace_seconds":60,"termination_wait_seconds":30,"skeleton_max_bytes":1048576}}}`
		rec = doAdminServerConfigReq(t, srv, http.MethodPut, putBody)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var putResp map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
		warnings, _ := putResp["warnings"].([]any)
		assert.NotEmpty(t, warnings, "expected >=90s window warning")

		got := ops.HomeStorage()
		assert.Equal(t, config.HomeStorageBackendNFS, got.Homes)
		require.NotNil(t, got.HomesOptions)
		assert.Equal(t, config.HomeStorageLeafBroker, got.HomesOptions.Leaf)
		assert.Equal(t, 60, got.HomesOptions.StopGraceSeconds)
		assert.Equal(t, 30, got.HomesOptions.TerminationWaitSeconds)
		assert.Equal(t, int64(1048576), got.HomesOptions.SkeletonMaxBytes)

		// GET now returns home_storage.
		rec = doAdminServerConfigReq(t, srv, http.MethodGet, "")
		require.Equal(t, http.StatusOK, rec.Code)
		var getResp2 ServerConfigDBResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getResp2))
		require.NotNil(t, getResp2.HomeStorage)
		assert.Equal(t, config.HomeStorageBackendNFS, getResp2.HomeStorage.Homes)

		// PUT null clears home_storage back to inherit.
		rec = doAdminServerConfigReq(t, srv, http.MethodPut, `{"home_storage":null}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.True(t, ops.HomeStorage().IsEmpty())
	})

	t.Run("ineligible hub rejects homes=nfs with 422 but allows local", func(t *testing.T) {
		// NFS without pv_name is ineligible.
		ps := nfsEligibleProjectStorage()
		ps.NFS.Shares[0].PVName = ""
		srv, ops := setupHomeStorageDBServer(t, ps, true)

		rec := doAdminServerConfigReq(t, srv, http.MethodGet, "")
		require.Equal(t, http.StatusOK, rec.Code)
		var getResp ServerConfigDBResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getResp))
		require.NotNil(t, getResp.ProjectStorageHomesEligibility)
		assert.False(t, getResp.ProjectStorageHomesEligibility.Eligible)

		rec = doAdminServerConfigReq(t, srv, http.MethodPut, `{"home_storage":{"homes":"nfs"}}`)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "pv_name")

		// Setting local is still permitted.
		rec = doAdminServerConfigReq(t, srv, http.MethodPut, `{"home_storage":{"homes":"local"}}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, config.HomeStorageBackendLocal, ops.HomeStorage().Homes)
	})

	t.Run("experiment off refuses homes=nfs with 412 but allows local and clear", func(t *testing.T) {
		srv, ops := setupHomeStorageDBServer(t, nfsEligibleProjectStorage(), false)

		rec := doAdminServerConfigReq(t, srv, http.MethodGet, "")
		require.Equal(t, http.StatusOK, rec.Code)
		var getResp ServerConfigDBResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getResp))
		require.NotNil(t, getResp.ProjectStorageHomesEligibility)
		assert.True(t, getResp.ProjectStorageHomesEligibility.Eligible)
		assert.False(t, getResp.ProjectStorageHomesEligibility.ExperimentEnabled)

		rec = doAdminServerConfigReq(t, srv, http.MethodPut, `{"home_storage":{"homes":"nfs"}}`)
		require.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), experiments.K8sNFSHome)

		rec = doAdminServerConfigReq(t, srv, http.MethodPut, `{"home_storage":{"homes":"local"}}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, config.HomeStorageBackendLocal, ops.HomeStorage().Homes)
	})

	t.Run("invalid values rejected with 422", func(t *testing.T) {
		srv, _ := setupHomeStorageDBServer(t, nfsEligibleProjectStorage(), true)
		rec := doAdminServerConfigReq(t, srv, http.MethodPut, `{"home_storage":{"homes":"invalid"}}`)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	})
}

func TestHomeStorage_DescriptorDiffSeparation(t *testing.T) {
	ctx := context.Background()
	srv, ops := setupHomeStorageDBServer(t, nfsEligibleProjectStorage(), true)

	// Store live DB home_storage override = nfs while Hub and Broker startup
	// settings.yaml both have homes = local.
	_, err := ops.Update(ctx, opsettings.HomeStorageSectionName, json.RawMessage(`{"homes":"nfs"}`), "admin", -1, "managed")
	require.NoError(t, err)
	assert.Equal(t, config.HomeStorageBackendNFS, ops.HomeStorage().Homes)

	// Create a shared-plain project and broker reporting startup homes = local.
	broker := &store.RuntimeBroker{
		ID:       "11111111-1111-4111-8111-111111111111",
		Slug:     "broker-homes-sep",
		Name:     "broker-homes-sep",
		Endpoint: "http://127.0.0.1:9999",
		Status:   store.BrokerStatusOnline,
		WorkspaceStorage: &api.BrokerWorkspaceStorage{
			Backend: config.WorkspaceStorageBackendNFS,
			Homes:   config.HomeStorageBackendLocal,
			NFS: &api.BrokerNFSWorkspaceStorage{
				Server:      "10.0.0.10",
				Export:      "/export",
				SubPathRoot: "projects",
			},
		},
	}
	require.NoError(t, srv.store.CreateRuntimeBroker(ctx, broker))

	proj := &store.Project{
		ID:                     "22222222-2222-4222-8222-222222222222",
		Slug:                   "proj-homes-sep",
		Name:                   "proj-homes-sep",
		Labels:                 map[string]string{store.LabelWorkspaceMode: store.WorkspaceModeShared},
		DefaultRuntimeBrokerID: broker.ID,
	}
	require.NoError(t, srv.store.CreateProject(ctx, proj))

	agent := &store.Agent{
		ID:              "33333333-3333-4333-8333-333333333333",
		Slug:            "agent-homes-sep",
		Name:            "agent-homes-sep",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
	}

	d := NewHTTPAgentDispatcher(srv.store, false, slog.Default())
	d.SetStorageLayout(srv.projectStorageLayout)

	// Startup layouts match (both homes=local), so storageLayoutPrecheck must
	// NOT return a 409 conflict even though live DB home_storage.homes = nfs.
	err = d.storageLayoutPrecheck(ctx, agent)
	assert.NoError(t, err, "live DB home_storage override must not trigger 409 DescriptorDiff mismatch")

	// Control: when broker startup homes disagrees with Hub startup homes,
	// storageLayoutPrecheck still catches the startup mismatch (proving the
	// check actually executed).
	broker.WorkspaceStorage.Homes = config.HomeStorageBackendNFS
	require.NoError(t, srv.store.UpdateRuntimeBroker(ctx, broker))
	err = d.storageLayoutPrecheck(ctx, agent)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "homes")
}

func TestHomeStorage_DispatchWire(t *testing.T) {
	// Empty override returns nil wire value.
	assert.Nil(t, withDispatchHomeStorage(nil, opsettings.HomeStorageSettings{}))

	// Populated override round-trips through JSON into api.HubAgentDefaults.
	hs := opsettings.HomeStorageSettings{
		Homes: config.HomeStorageBackendNFS,
		HomesOptions: &opsettings.HomeStorageOptions{
			Leaf:                   config.HomeStorageLeafBroker,
			StopGraceSeconds:       45,
			TerminationWaitSeconds: 20,
			SkeletonMaxBytes:       128 << 20,
		},
	}
	remote := withDispatchHomeStorage(nil, hs)
	require.NotNil(t, remote)
	require.NotNil(t, remote.HomeStorage)

	raw, err := json.Marshal(remote)
	require.NoError(t, err)
	var decoded api.HubAgentDefaults
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.False(t, decoded.IsEmpty())
	require.NotNil(t, decoded.HomeStorage)
	assert.Equal(t, config.HomeStorageBackendNFS, decoded.HomeStorage.Homes)
	assert.Equal(t, config.HomeStorageLeafBroker, decoded.HomeStorage.Leaf)
	assert.Equal(t, 45, decoded.HomeStorage.StopGraceSeconds)
	assert.Equal(t, 20, decoded.HomeStorage.TerminationWaitSeconds)
	assert.Equal(t, int64(128<<20), decoded.HomeStorage.SkeletonMaxBytes)

	// Test-admin policy must classify home_storage as deny.
	assert.Equal(t, testAdminPolicyDeny, testAdminSettingsSectionPolicy[opsettings.HomeStorageSectionName])
}
