//go:build !no_sqlite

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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// downloadPathStorage records each Download path and fails it, so a build
// stops as soon as it starts reading harness-config files.
type downloadPathStorage struct {
	storage.Storage
	paths []string
}

func (s *downloadPathStorage) Download(_ context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	s.paths = append(s.paths, objectPath)
	return nil, nil, errors.New("download stopped by test")
}

// TestResolveBuildHarnessConfigImage_WiresObjectPath: the
// build-harness-config-image executor the hub resolves reads each file at
// harnessConfigFileObjectPath (its required ObjectPath option).
func TestResolveBuildHarnessConfigImage_WiresObjectPath(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	stor := &downloadPathStorage{}
	srv.SetStorage(stor)
	hc := &store.HarnessConfig{
		ID: tid("objpath-hc"), Name: "objpath", Slug: "objpath", Harness: "claude",
		Scope: store.HarnessConfigScopeGlobal, Status: store.HarnessConfigStatusActive,
		StoragePath: "harness-configs/objpath",
		Files:       []store.TemplateFile{{Path: "Dockerfile"}},
	}
	require.NoError(t, s.CreateHarnessConfig(ctx, hc))
	got, err := s.GetHarnessConfig(ctx, hc.ID)
	require.NoError(t, err)
	require.Len(t, got.Files, 1)

	exec, err := srv.resolveMaintenanceExecutor("build-harness-config-image")
	require.NoError(t, err)
	err = exec.Run(ctx, io.Discard, map[string]string{"harness_config_id": hc.ID})
	require.ErrorContains(t, err, "download stopped by test")
	require.Equal(t, []string{harnessConfigFileObjectPath(got, got.Files[0])}, stor.paths)
}

func TestBuildHarnessConfigImage_HARefusal(t *testing.T) {
	ctx := context.Background()
	admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")

	t.Run("HA hub refuses run with 403 and marks operation not applicable", func(t *testing.T) {
		srv, s := newTestServerWithStore(t)
		srv.config.HA = true

		// GET reports applicable=false.
		getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/build-harness-config-image", nil)
		getReq = getReq.WithContext(contextWithIdentity(getReq.Context(), admin))
		getRR := httptest.NewRecorder()
		srv.handleAdminMaintenanceOps(getRR, getReq)
		require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())

		var opResp maintenanceOperationWithLastRunResponse
		require.NoError(t, json.Unmarshal(getRR.Body.Bytes(), &opResp))
		require.False(t, opResp.Applicable)

		// POST .../run returns 403 Forbidden with explanatory message and creates no run record.
		runReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/operations/build-harness-config-image/run", nil)
		runReq = runReq.WithContext(contextWithIdentity(runReq.Context(), admin))
		runRR := httptest.NewRecorder()
		srv.handleAdminMaintenanceOps(runRR, runReq)
		require.Equal(t, http.StatusForbidden, runRR.Code, runRR.Body.String())

		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(runRR.Body.Bytes(), &errResp))
		require.Equal(t, ErrCodeForbidden, errResp.Error.Code)
		require.Equal(t, "Container image builds are disabled on HA hubs; harness-config images are built and pushed by operator CI/CD.", errResp.Error.Message)

		runs, err := s.ListMaintenanceRuns(ctx, "build-harness-config-image", 10)
		require.NoError(t, err)
		require.Empty(t, runs)

		// Defense-in-depth executor resolution also refuses on HA.
		_, err = srv.resolveMaintenanceExecutor("build-harness-config-image")
		require.ErrorContains(t, err, "disabled on HA hubs")
	})

	t.Run("single-node hub reports operation applicable and resolves executor", func(t *testing.T) {
		srv, _ := newTestServerWithStore(t)
		require.False(t, srv.config.HA)

		getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/build-harness-config-image", nil)
		getReq = getReq.WithContext(contextWithIdentity(getReq.Context(), admin))
		getRR := httptest.NewRecorder()
		srv.handleAdminMaintenanceOps(getRR, getReq)
		require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())

		var opResp maintenanceOperationWithLastRunResponse
		require.NoError(t, json.Unmarshal(getRR.Body.Bytes(), &opResp))
		require.True(t, opResp.Applicable)

		exec, err := srv.resolveMaintenanceExecutor("build-harness-config-image")
		require.NoError(t, err)
		require.NotNil(t, exec)
	})
}
