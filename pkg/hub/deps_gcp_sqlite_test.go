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
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleAdminGCPQuota_ConfiguredWithRealStore(t *testing.T) {
	srv, st, _ := testServerWithMinting(t)
	srv.config.GCPProjectID = "hub-gcp-proj"
	srv.config.GCPMintCapGlobal = 50
	srv.config.GCPMintCapPerProject = 10

	ctx := context.Background()
	proj := &store.Project{
		ID:   tid("proj-quota-1"),
		Name: "Quota Project",
		Slug: "quota-project",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	require.NoError(t, st.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
		ID:        tid("sa-quota-1"),
		Scope:     store.ScopeProject,
		ScopeID:   proj.ID,
		Email:     "sa-quota-1@hub-gcp-proj.iam.gserviceaccount.com",
		ProjectID: "hub-gcp-proj",
		Managed:   true,
	}))
	// Unmanaged SA must not be counted toward minted quota.
	require.NoError(t, st.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
		ID:        tid("sa-quota-unmanaged"),
		Scope:     store.ScopeProject,
		ScopeID:   proj.ID,
		Email:     "sa-unmanaged@hub-gcp-proj.iam.gserviceaccount.com",
		ProjectID: "hub-gcp-proj",
		Managed:   false,
	}))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/gcp-quota", nil)
	srv.handleAdminGCPQuota(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

	var resp GCPQuotaResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.MintingConfigured)
	assert.Equal(t, "hub-gcp-proj", resp.GCPProjectID)
	assert.Equal(t, 1, resp.GlobalMinted)
	assert.Equal(t, 50, resp.GlobalCap)
	assert.Equal(t, 10, resp.PerProjectCap)
	require.Len(t, resp.Projects, 1)
	assert.Equal(t, GCPQuotaProjectInfo{
		ProjectID:   proj.ID,
		ProjectName: proj.Name,
		Minted:      1,
	}, resp.Projects[0])
}
