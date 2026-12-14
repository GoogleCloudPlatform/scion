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

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateProject_RejectsSharedDirs(t *testing.T) {
	srv, s := testServer(t)
	project := createTestGitProject(t, srv, "Shared Dir Patch Guard", "github.com/test/shared-dir-patch-guard")
	project.SharedDirs = []api.SharedDir{{Name: "scratchpad"}}
	require.NoError(t, s.UpdateProject(context.Background(), project))

	for _, tc := range []struct {
		name      string
		body      string
		wantField string
	}{
		{name: "camelCase empty slice", body: `{"sharedDirs":[]}`, wantField: "sharedDirs"},
		{name: "snake_case empty slice", body: `{"shared_dirs":[]}`, wantField: "shared_dirs"},
		{name: "camelCase null with snake_case empty slice", body: `{"sharedDirs":null,"shared_dirs":[]}`, wantField: "shared_dirs"},
		{name: "camelCase non-empty with name", body: `{"name":"Renamed","sharedDirs":[{"name":"other"}]}`, wantField: "sharedDirs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+project.ID, json.RawMessage(tc.body))
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())

			var resp ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, ErrCodeValidationError, resp.Error.Code)
			assert.Contains(t, resp.Error.Message, "/api/v1/projects/{id}/shared-dirs")
			assert.Contains(t, resp.Error.Message, "/api/v1/admin/project-defaults")
			assert.Equal(t, tc.wantField, resp.Error.Details["field"])

			// Project remains unchanged.
			got, err := s.GetProject(context.Background(), project.ID)
			require.NoError(t, err)
			assert.Equal(t, "Shared Dir Patch Guard", got.Name)
			require.Len(t, got.SharedDirs, 1)
			assert.Equal(t, "scratchpad", got.SharedDirs[0].Name)
		})
	}

	// JSON null values for sharedDirs / shared_dirs are treated as omitted for
	// backward compatibility with generated SDKs that serialize nil slices as null.
	for _, tc := range []struct {
		name     string
		body     string
		wantName string
	}{
		{name: "camelCase null", body: `{"name":"Renamed Camel Null","sharedDirs":null}`, wantName: "Renamed Camel Null"},
		{name: "snake_case null", body: `{"name":"Renamed Snake Null","shared_dirs":null}`, wantName: "Renamed Snake Null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+project.ID, json.RawMessage(tc.body))
			assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

			got, err := s.GetProject(context.Background(), project.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantName, got.Name)
			require.Len(t, got.SharedDirs, 1)
			assert.Equal(t, "scratchpad", got.SharedDirs[0].Name)
		})
	}

	// Normal PATCH without sharedDirs continues to succeed.
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+project.ID, map[string]any{"name": "Renamed Project"})
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	got, err := s.GetProject(context.Background(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed Project", got.Name)

	// Deleting scratchpad while default_scratchpad is on returns 409 naming the admin endpoint.
	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"/shared-dirs/scratchpad", nil)
	assert.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "/api/v1/admin/project-defaults")
}
