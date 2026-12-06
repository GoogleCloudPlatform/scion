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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectService_JiraTriggerSettings(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody UpdateProjectJiraTriggerSettingsRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(ProjectJiraTriggerSettings{
				TriggersEnabled: true,
				Linked:          true,
				Warnings:        []string{`trigger "mention" uses previous ASA; recompile preset`},
			})
		case http.MethodPut:
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			enabled := false
			if gotBody.TriggersEnabled != nil {
				enabled = *gotBody.TriggersEnabled
			}
			_ = json.NewEncoder(w).Encode(ProjectJiraTriggerSettings{
				TriggersEnabled: enabled,
				Linked:          true,
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	ctx := context.Background()
	got, err := c.Projects().GetJiraTriggerSettings(ctx, "proj-1")
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, gotMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/trigger-sources/jira", gotPath)
	assert.True(t, got.TriggersEnabled)
	assert.True(t, got.Linked)
	require.Len(t, got.Warnings, 1)
	assert.Contains(t, got.Warnings[0], "recompile preset")

	enabled := false
	updated, err := c.Projects().UpdateJiraTriggerSettings(ctx, "proj-1", &UpdateProjectJiraTriggerSettingsRequest{
		TriggersEnabled: &enabled,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, gotMethod)
	assert.Equal(t, "/api/v1/projects/proj-1/trigger-sources/jira", gotPath)
	require.NotNil(t, gotBody.TriggersEnabled)
	assert.False(t, *gotBody.TriggersEnabled)
	assert.False(t, updated.TriggersEnabled)
	assert.True(t, updated.Linked)

	_, err = c.Projects().GetJiraTriggerSettings(ctx, "")
	assert.Error(t, err)
	_, err = c.Projects().UpdateJiraTriggerSettings(ctx, "", &UpdateProjectJiraTriggerSettingsRequest{TriggersEnabled: &enabled})
	assert.Error(t, err)
	_, err = c.Projects().UpdateJiraTriggerSettings(ctx, "proj-1", nil)
	assert.Error(t, err)
}
