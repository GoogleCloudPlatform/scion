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

//go:build unix && !no_sqlite

package hub

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHubLeafCreation_NFSDefaultOwnerAndConfiguredUID verifies that when
// server.project_storage.nfs.uid/gid are unset (0), Hub-created shared-dir
// leaves are chowned to projectfs.DefaultLeafOwnerID (1000:1000) on creation,
// existing leaves are never re-chowned, and explicitly configured uid/gid are
// honoured unchanged.
func TestHubLeafCreation_NFSDefaultOwnerAndConfiguredUID(t *testing.T) {
	f := newWorkspaceLayoutFixture(t)
	f.useNFS()
	// Explicitly leave NFS UID and GID unset (0).
	f.srv.config.ProjectStorageConfig.NFS.UID = 0
	f.srv.config.ProjectStorageConfig.NFS.GID = 0

	var chowns [][2]int
	t.Cleanup(shareddirs.SetOwnerHooksForTest(func() int { return 0 }, func(_ int, uid, gid int) error {
		chowns = append(chowns, [2]int{uid, gid})
		return nil
	}))

	ctx := context.Background()
	project := &store.Project{ID: tid("project-leaf-owner"), Slug: "leaf-owner", Name: "Leaf Owner"}
	require.NoError(t, f.s.CreateProject(ctx, project))

	// 1. Newly created leaf with unset uid/gid gets default 1000:1000.
	rec := doRequest(t, f.srv, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/shared-dirs", project.ID),
		map[string]interface{}{"name": "default-owned"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	require.Equal(t, [][2]int{{projectfs.DefaultLeafOwnerID, projectfs.DefaultLeafOwnerID}}, chowns,
		"hub-created leaf must get default owner 1000:1000 when nfs.uid/gid are unset")

	// 2. Opening the now-existing leaf with createIfMissing=true must NOT re-chown it.
	updatedProject, err := f.s.GetProject(ctx, project.ID)
	require.NoError(t, err)
	res, err := f.srv.resolveSharedDirPath(ctx, updatedProject, "default-owned")
	require.NoError(t, err)
	root, err := f.srv.openSharedDirRoot(res, true)
	require.NoError(t, err)
	_ = root.Close()
	assert.Len(t, chowns, 1, "existing leaf must not be re-chowned")

	// 3. Explicitly configured uid/gid is honoured unchanged for newly created leaves.
	f.srv.config.ProjectStorageConfig.NFS.UID = 2000
	f.srv.config.ProjectStorageConfig.NFS.GID = 2001
	rec = doRequest(t, f.srv, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/shared-dirs", project.ID),
		map[string]interface{}{"name": "custom-owned"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, [][2]int{
		{projectfs.DefaultLeafOwnerID, projectfs.DefaultLeafOwnerID},
		{2000, 2001},
	}, chowns, "configured nfs.uid/gid must be honoured for newly created leaves")
}
