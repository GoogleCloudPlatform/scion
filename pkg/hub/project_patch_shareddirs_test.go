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
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpdateProject_RejectsSharedDirs verifies PATCH /api/v1/projects/{id}
// refuses sharedDirs / shared_dirs payloads with 400 validation_error instead
// of silently returning 200 OK while leaving sharedDirs untouched
// (GoogleCloudPlatform/scion#7311).
func TestUpdateProject_RejectsSharedDirs(t *testing.T) {
	srv, st := testServer(t)
	project := createTestGitProject(t, srv, "SharedDirs Patch Reject", "github.com/test/shareddirs-patch-reject")
	declareSharedDir(t, srv, project.ID, "scratchpad")

	cases := []struct {
		name      string
		body      map[string]interface{}
		wantField string
	}{
		{
			name:      "empty sharedDirs array",
			body:      map[string]interface{}{"sharedDirs": []interface{}{}},
			wantField: "sharedDirs",
		},
		{
			name:      "non-empty sharedDirs alongside name",
			body:      map[string]interface{}{"name": "Should Not Apply", "sharedDirs": []map[string]interface{}{{"name": "cache"}}},
			wantField: "sharedDirs",
		},
		{
			name:      "null sharedDirs",
			body:      map[string]interface{}{"sharedDirs": nil},
			wantField: "sharedDirs",
		},
		{
			name:      "snake_case shared_dirs",
			body:      map[string]interface{}{"shared_dirs": []interface{}{}},
			wantField: "shared_dirs",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+project.ID, tc.body)
			require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())

			var resp ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, ErrCodeValidationError, resp.Error.Code)
			assert.Contains(t, resp.Error.Message, "/shared-dirs")
			assert.Equal(t, tc.wantField, resp.Error.Details["field"])

			got, err := st.GetProject(context.Background(), project.ID)
			require.NoError(t, err)
			assert.Equal(t, "SharedDirs Patch Reject", got.Name, "refused PATCH must not partially mutate project")
			require.Len(t, got.SharedDirs, 1)
			assert.Equal(t, "scratchpad", got.SharedDirs[0].Name)
		})
	}
}

// TestDeleteScratchpad_AllowedWhenK8sAutoDisablesDefault verifies that when
// default_scratchpad is auto-disabled on Kubernetes without NFS or
// shared_dir_storage_class, an existing scratchpad shared dir can be removed
// with DELETE /api/v1/projects/{id}/shared-dirs/scratchpad (204) instead of
// returning 409 Conflict.
func TestDeleteScratchpad_AllowedWhenK8sAutoDisablesDefault(t *testing.T) {
	srv, st := testServer(t)
	k8sBoot := koanfFromMap(t, map[string]any{
		"active_profile": "default",
		"profiles":       map[string]any{"default": map[string]any{"runtime": "kubernetes"}},
		"runtimes":       map[string]any{"kubernetes": map[string]any{"type": "kubernetes"}},
	})
	ops := NewOperationalSettings(newFakeHubSettingStore(), k8sBoot, emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.operationalSettings.Store(ops)

	// New project should not auto-seed scratchpad.
	project := createTestGitProject(t, srv, "K8s No Scratchpad", "github.com/test/k8s-no-scratchpad")
	fresh, err := st.GetProject(context.Background(), project.ID)
	require.NoError(t, err)
	assert.Empty(t, fresh.SharedDirs)

	// If scratchpad is explicitly added later, DELETE succeeds (204) rather than 409.
	declareSharedDir(t, srv, project.ID, "scratchpad")
	rec := doRequest(t, srv, http.MethodDelete, fmt.Sprintf("/api/v1/projects/%s/shared-dirs/scratchpad", project.ID), nil)
	assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

	after, err := st.GetProject(context.Background(), project.ID)
	require.NoError(t, err)
	assert.Empty(t, after.SharedDirs)
}
