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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectSettings_RetiredProfileFieldsRejectedAndIgnored(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project := &store.Project{
		ID:   tid("proj-retired-profile-fields"),
		Name: "Retired Profile Fields",
		Slug: "retired-profile-fields",
		Annotations: map[string]string{
			projectSettingActiveProfile:                            "gke",
			store.AnnotationProjectDefaultGCPIdentitySAIDByProfile: `{"gke":"sa-1"}`,
			projectSettingDefaultTemplate:                          "claude",
		},
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// GET ignores stale legacy annotations and never emits retired fields.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.Equal(t, "claude", raw["defaultTemplate"])
	assert.NotContains(t, raw, "activeProfile")
	assert.NotContains(t, raw, "defaultGCPIdentityServiceAccountIDByProfile")

	// PUT rejects activeProfile with 400.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", map[string]any{
		"activeProfile": "gke",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// PUT rejects defaultGCPIdentityServiceAccountIDByProfile with 400.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/settings", map[string]any{
		"defaultGCPIdentityServiceAccountIDByProfile": map[string]string{"gke": "sa-1"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

func TestUserPreferences_RetiredDefaultProfileIgnoredOnPatch(t *testing.T) {
	srv, s := testServer(t)
	u := newHubMemberUser(t, s, "retired-pref-user")

	rec := doRequestAsUser(t, srv, u, http.MethodPatch, "/api/v1/users/"+u.ID, map[string]any{
		"preferences": map[string]any{
			"defaultProfile":  "gke",
			"defaultTemplate": "claude",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "defaultProfile")
	assert.Contains(t, rec.Body.String(), `"defaultTemplate":"claude"`)
}
