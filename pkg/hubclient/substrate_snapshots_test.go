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

func TestAgentService_SnapshotTagAndRevert(t *testing.T) {
	var (
		gotPath string
		gotBody map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
		}
		w.Header().Set("Content-Type", "application/json")
		switch gotPath {
		case "/api/v1/agents/a1/snapshot-tag":
			_ = json.NewEncoder(w).Encode(SnapshotTagResponse{
				Agent: &Agent{ID: "a1"},
				Tag:   &SnapshotTagInfo{Atespace: "proj-1", Name: "warm-main", Published: true},
			})
		case "/api/v1/agents/a1/revert":
			_ = json.NewEncoder(w).Encode(RevertAgentResponse{
				Agent:    &Agent{ID: "a1"},
				Reverted: true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := New(srv.URL)
	require.NoError(t, err)

	tagResp, err := client.Agents().SnapshotTag(context.Background(), "a1", &SnapshotTagRequest{
		Name:      "warm-main",
		Published: true,
		Force:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/agents/a1/snapshot-tag", gotPath)
	assert.Equal(t, "warm-main", gotBody["name"])
	assert.Equal(t, true, gotBody["published"])
	assert.Equal(t, true, gotBody["force"])
	require.NotNil(t, tagResp.Tag)
	assert.Equal(t, "warm-main", tagResp.Tag.Name)

	revResp, err := client.Agents().Revert(context.Background(), "a1")
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/agents/a1/revert", gotPath)
	assert.Nil(t, gotBody)
	assert.True(t, revResp.Reverted)

	revOptResp, err := client.Agents().RevertWithOptions(context.Background(), "a1", &RevertAgentRequest{Force: true})
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/agents/a1/revert", gotPath)
	assert.Equal(t, true, gotBody["force"])
	assert.True(t, revOptResp.Reverted)
}
