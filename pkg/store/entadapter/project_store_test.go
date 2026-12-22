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

package entadapter

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestProjectStore(t *testing.T) *ProjectStore {
	t.Helper()
	client := enttest.NewClient(t)
	return NewProjectStore(client)
}

func newProject(seq int) *store.Project {
	id := uuid.NewString()
	return &store.Project{
		ID:     id,
		Name:   "Project " + id[:8],
		Slug:   "project-" + id[:8],
		Labels: map[string]string{"seq": id[:4]},
	}
}

func TestProject_CreateGet(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	p.GitRemote = "https://github.com/acme/repo.git"
	p.OwnerID = uuid.NewString()
	require.NoError(t, ps.CreateProject(ctx, p))
	assert.False(t, p.Created.IsZero())
	assert.False(t, p.Updated.IsZero())

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, p.ID, got.ID)
	assert.Equal(t, p.Name, got.Name)
	assert.Equal(t, p.Slug, got.Slug)
	assert.Equal(t, "https://github.com/acme/repo.git", got.GitRemote)
	assert.Equal(t, store.ProjectTypeHubManaged, got.ProjectType) // computed default
}

func TestProject_CreateDuplicateSlug(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p1 := newProject(1)
	p1.Slug = "dup-slug"
	require.NoError(t, ps.CreateProject(ctx, p1))

	p2 := newProject(2)
	p2.Slug = "dup-slug"
	err := ps.CreateProject(ctx, p2)
	assert.ErrorIs(t, err, store.ErrAlreadyExists)
}

func TestProject_GetNotFound(t *testing.T) {
	ps := newTestProjectStore(t)
	_, err := ps.GetProject(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestProject_GetBySlugCaseInsensitive(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	p.Slug = "MixedCase-Slug"
	require.NoError(t, ps.CreateProject(ctx, p))

	got, err := ps.GetProjectBySlugCaseInsensitive(ctx, "mixedcase-slug")
	require.NoError(t, err)
	assert.Equal(t, p.ID, got.ID)

	// Exact (case-sensitive) lookup must not match a different case.
	_, err = ps.GetProjectBySlug(ctx, "mixedcase-slug")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestProject_GetByGitRemote(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	remote := "https://github.com/acme/shared.git"
	for i := 0; i < 2; i++ {
		p := newProject(i)
		p.GitRemote = remote
		require.NoError(t, ps.CreateProject(ctx, p))
	}
	other := newProject(99)
	other.GitRemote = "https://github.com/acme/other.git"
	require.NoError(t, ps.CreateProject(ctx, other))

	got, err := ps.GetProjectsByGitRemote(ctx, remote)
	require.NoError(t, err)
	assert.Len(t, got, 2)

	none, err := ps.GetProjectsByGitRemote(ctx, "https://github.com/none.git")
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestProject_NextAvailableSlug(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	slug, err := ps.NextAvailableSlug(ctx, "myproj")
	require.NoError(t, err)
	assert.Equal(t, "myproj", slug)

	p := newProject(1)
	p.Slug = "myproj"
	require.NoError(t, ps.CreateProject(ctx, p))

	slug, err = ps.NextAvailableSlug(ctx, "myproj")
	require.NoError(t, err)
	assert.Equal(t, "myproj-1", slug)

	p2 := newProject(2)
	p2.Slug = "myproj-1"
	require.NoError(t, ps.CreateProject(ctx, p2))

	slug, err = ps.NextAvailableSlug(ctx, "myproj")
	require.NoError(t, err)
	assert.Equal(t, "myproj-2", slug)
}

func TestProject_Update(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	require.NoError(t, ps.CreateProject(ctx, p))

	p.Name = "Renamed"
	p.GitRemote = "https://github.com/acme/renamed.git"
	installID := int64(424242)
	p.GitHubInstallationID = &installID
	require.NoError(t, ps.UpdateProject(ctx, p))

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed", got.Name)
	assert.Equal(t, "https://github.com/acme/renamed.git", got.GitRemote)
	require.NotNil(t, got.GitHubInstallationID)
	assert.Equal(t, int64(424242), *got.GitHubInstallationID)
}

// TestProject_SetProjectOwnerID pins that SetProjectOwnerID writes only
// owner_id (name, git remote and labels are left untouched) and returns
// ErrNotFound for a missing project. It does not model a concurrent stale
// writer; that interleaving is guarded by review at the call site.
func TestProject_SetProjectOwnerID(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	p.OwnerID = uuid.NewString()
	require.NoError(t, ps.CreateProject(ctx, p))

	// Give the project non-default name and git remote values to check below.
	p.Name = "Renamed"
	p.GitRemote = "https://github.com/acme/renamed.git"
	require.NoError(t, ps.UpdateProject(ctx, p))

	newOwner := uuid.NewString()
	require.NoError(t, ps.SetProjectOwnerID(ctx, p.ID, newOwner))

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, newOwner, got.OwnerID)
	assert.Equal(t, "Renamed", got.Name, "SetProjectOwnerID must not touch other fields")
	assert.Equal(t, "https://github.com/acme/renamed.git", got.GitRemote)
	assert.Equal(t, p.Labels, got.Labels)

	assert.ErrorIs(t, ps.SetProjectOwnerID(ctx, uuid.NewString(), newOwner), store.ErrNotFound)
}

// TestProjectOwnerID_UpdateProjectDoesNotWriteOwnerID pins the store
// contract from ptone/scion#2597: the general UpdateProject never writes
// owner_id, so a caller holding a stale row cannot undo an ownership
// transfer, and SetProjectOwnerID remains the only writer. It also pins that
// UpdateProject refreshes p.OwnerID from the stored row. It runs against
// SQLite by default and against Postgres in make test-launch-store-postgres.
func TestProjectOwnerID_UpdateProjectDoesNotWriteOwnerID(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	original := uuid.NewString()
	p := newProject(1)
	p.OwnerID = original
	require.NoError(t, ps.CreateProject(ctx, p))

	// A stale or hostile full-row write carrying a different OwnerID updates
	// the other fields but leaves owner_id alone.
	stale, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	stale.Name = "Renamed"
	stale.OwnerID = uuid.NewString()
	require.NoError(t, ps.UpdateProject(ctx, stale))
	assert.Equal(t, original, stale.OwnerID, "UpdateProject must refresh p.OwnerID from the stored row")

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed", got.Name)
	assert.Equal(t, original, got.OwnerID, "UpdateProject must not write owner_id")

	// Clearing OwnerID through UpdateProject is ignored too.
	got.OwnerID = ""
	require.NoError(t, ps.UpdateProject(ctx, got))
	got, err = ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, original, got.OwnerID, "UpdateProject must not clear owner_id")

	// The dedicated writer still changes it.
	transferred := uuid.NewString()
	require.NoError(t, ps.SetProjectOwnerID(ctx, p.ID, transferred))

	// Interleaving: a row read before the transfer is written back after it.
	// The transfer must survive.
	before := *got
	before.Name = "Renamed again"
	require.NoError(t, ps.UpdateProject(ctx, &before))
	assert.Equal(t, transferred, before.OwnerID, "UpdateProject must refresh p.OwnerID to the transferred owner")

	got, err = ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed again", got.Name)
	assert.Equal(t, transferred, got.OwnerID, "a stale full-row write must not undo SetProjectOwnerID")
}

// TestProjectOwnerID_UpdateProjectNilReturnsInvalidInput pins that
// UpdateProject rejects a nil project with store.ErrInvalidInput instead of
// panicking.
func TestProjectOwnerID_UpdateProjectNilReturnsInvalidInput(t *testing.T) {
	ps := newTestProjectStore(t)
	var err error
	require.NotPanics(t, func() { err = ps.UpdateProject(context.Background(), nil) })
	assert.ErrorIs(t, err, store.ErrInvalidInput)
}

// TestProject_UpdateProjectGitHubAppStatus pins G3 S7 / G1 S1 / G1 S4:
// UpdateProjectGitHubAppStatus writes only github_app_status and leaves every
// other field untouched so a concurrent admin unbind or remote change is never
// reverted by a status writer holding a stale project snapshot.
func TestProject_UpdateProjectGitHubAppStatus(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	instID := int64(4242)
	p := &store.Project{
		ID:                   uuid.NewString(),
		Name:                 "Status Narrow Update",
		Slug:                 "status-narrow-update",
		GitRemote:            "https://github.com/acme/widgets",
		GitHubInstallationID: &instID,
		Annotations:          map[string]string{"k": "v1"},
	}
	require.NoError(t, ps.CreateProject(ctx, p))

	// Simulate a concurrent admin unbind and remote update after another caller
	// already took a snapshot of p.
	concurrent, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	concurrent.GitHubInstallationID = nil
	concurrent.GitRemote = "https://github.com/acme/renamed"
	concurrent.Annotations = map[string]string{"k": "v2"}
	require.NoError(t, ps.UpdateProject(ctx, concurrent))

	// Now write only GitHubAppStatus using the narrow store method.
	now := time.Now().UTC().Truncate(time.Microsecond)
	status := &store.GitHubAppProjectStatus{
		State:        store.GitHubAppStateError,
		ErrorCode:    "association_unauthorized",
		ErrorMessage: "fixed content-free message",
		LastChecked:  now,
		LastError:    &now,
	}
	require.NoError(t, ps.UpdateProjectGitHubAppStatus(ctx, p.ID, status))

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	require.NotNil(t, got.GitHubAppStatus)
	assert.Equal(t, store.GitHubAppStateError, got.GitHubAppStatus.State)
	assert.Equal(t, "association_unauthorized", got.GitHubAppStatus.ErrorCode)
	assert.Equal(t, "fixed content-free message", got.GitHubAppStatus.ErrorMessage)
	assert.Nil(t, got.GitHubInstallationID, "narrow status write must not revert concurrent admin unbind")
	assert.Equal(t, "https://github.com/acme/renamed", got.GitRemote, "narrow status write must not revert concurrent remote update")
	assert.Equal(t, map[string]string{"k": "v2"}, got.Annotations, "narrow status write must not revert concurrent annotations")

	// Passing nil clears github_app_status without touching other columns.
	require.NoError(t, ps.UpdateProjectGitHubAppStatus(ctx, p.ID, nil))
	got, err = ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Nil(t, got.GitHubAppStatus)
	assert.Equal(t, "https://github.com/acme/renamed", got.GitRemote)

	// Missing project returns store.ErrNotFound.
	assert.ErrorIs(t, ps.UpdateProjectGitHubAppStatus(ctx, uuid.NewString(), status), store.ErrNotFound)
}

// TestProject_GitHubExtraRepos_CASAndUpdateProjectExcludes verifies that:
//   - UpdateProjectGitHubExtraRepos enforces CAS on the previous list's hash
//     (returning store.ErrVersionConflict on mismatch);
//   - UpdateProject never overwrites or clears github_extra_repos (and refreshes
//     the caller's struct from the stored value);
//   - MarkProjectGitHubExtraReposRemoved flags matching entries without deleting
//     them, and ClearProjectGitHubExtraReposRemoved clears the flag.
func TestProject_GitHubExtraRepos_CASAndUpdateProjectExcludes(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := &store.Project{
		ID:        uuid.NewString(),
		Name:      "Extra Repos Store Test",
		Slug:      "extra-repos-store-test",
		GitRemote: "https://github.com/acme/primary",
	}
	require.NoError(t, ps.CreateProject(ctx, p))

	emptyVer := store.HashGitHubExtraRepos(nil)
	assert.Equal(t, emptyVer, store.HashGitHubExtraRepos([]store.GitHubExtraRepo{}))

	// Wrong expectedVersion is rejected with ErrVersionConflict.
	_, err := ps.UpdateProjectGitHubExtraRepos(ctx, p.ID, "wrong-hash", []store.GitHubExtraRepo{
		{Repo: "acme/lib-a", AddedBy: "user-1", AddedAt: time.Now().UTC().Truncate(time.Microsecond)},
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Matching expectedVersion succeeds and returns the new version hash.
	now := time.Now().UTC().Truncate(time.Microsecond)
	initial := []store.GitHubExtraRepo{
		{Repo: "acme/lib-a", AddedBy: "user-1", AddedAt: now},
		{Repo: "Acme/Lib-B", AddedBy: "user-1", AddedAt: now},
	}
	ver1, err := ps.UpdateProjectGitHubExtraRepos(ctx, p.ID, emptyVer, initial)
	require.NoError(t, err)
	assert.Equal(t, store.HashGitHubExtraRepos(initial), ver1)

	// Reusing the stale emptyVer fails with ErrVersionConflict.
	_, err = ps.UpdateProjectGitHubExtraRepos(ctx, p.ID, emptyVer, nil)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Generic UpdateProject with a stale snapshot (nil or different GitHubExtraRepos)
	// must NOT overwrite or clear the column, and refreshes p.GitHubExtraRepos.
	stale, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	stale.Name = "Renamed Project"
	stale.GitHubExtraRepos = nil
	require.NoError(t, ps.UpdateProject(ctx, stale))
	assert.Len(t, stale.GitHubExtraRepos, 2, "UpdateProject must refresh caller's GitHubExtraRepos from stored row")

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed Project", got.Name)
	require.Len(t, got.GitHubExtraRepos, 2)
	assert.Equal(t, "acme/lib-a", got.GitHubExtraRepos[0].Repo)
	assert.Equal(t, "Acme/Lib-B", got.GitHubExtraRepos[1].Repo)

	// MarkProjectGitHubExtraReposRemoved matches case-insensitively and never deletes.
	removedAt := now.Add(time.Minute)
	flagged, err := ps.MarkProjectGitHubExtraReposRemoved(ctx, p.ID, []string{"acme/lib-b"}, removedAt)
	require.NoError(t, err)
	assert.Equal(t, 1, flagged)

	// Idempotent on redelivery.
	flaggedAgain, err := ps.MarkProjectGitHubExtraReposRemoved(ctx, p.ID, []string{"ACME/LIB-B"}, removedAt.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 0, flaggedAgain)

	got, err = ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, got.GitHubExtraRepos, 2)
	assert.Nil(t, got.GitHubExtraRepos[0].RemovedFromInstallationAt)
	require.NotNil(t, got.GitHubExtraRepos[1].RemovedFromInstallationAt)
	assert.True(t, got.GitHubExtraRepos[1].RemovedFromInstallationAt.Equal(removedAt))

	// ClearProjectGitHubExtraReposRemoved clears the flag when re-added.
	cleared, err := ps.ClearProjectGitHubExtraReposRemoved(ctx, p.ID, []string{"acme/lib-b"})
	require.NoError(t, err)
	assert.Equal(t, 1, cleared)

	got, err = ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Nil(t, got.GitHubExtraRepos[1].RemovedFromInstallationAt)

	// Clearing via UpdateProjectGitHubExtraRepos with current hash empties the list.
	ver2, err := ps.UpdateProjectGitHubExtraRepos(ctx, p.ID, store.HashGitHubExtraRepos(got.GitHubExtraRepos), nil)
	require.NoError(t, err)
	assert.Equal(t, emptyVer, ver2)

	got, err = ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, got.GitHubExtraRepos)

	// Missing project returns ErrNotFound.
	_, err = ps.UpdateProjectGitHubExtraRepos(ctx, uuid.NewString(), emptyVer, nil)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestProject_SharedDirsRoundTrip(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	p.SharedDirs = []api.SharedDir{{Name: "build-cache", ReadOnly: true, InWorkspace: true}}
	require.NoError(t, ps.CreateProject(ctx, p))

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, got.SharedDirs, 1)
	assert.Equal(t, "build-cache", got.SharedDirs[0].Name)
	assert.True(t, got.SharedDirs[0].ReadOnly)
	assert.True(t, got.SharedDirs[0].InWorkspace)
}

func TestProject_Delete(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	require.NoError(t, ps.CreateProject(ctx, p))
	require.NoError(t, ps.DeleteProject(ctx, p.ID))

	_, err := ps.GetProject(ctx, p.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	assert.ErrorIs(t, ps.DeleteProject(ctx, p.ID), store.ErrNotFound)
}

func TestProject_ListFilters(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	owner := uuid.NewString()
	instA := int64(77001)
	instB := int64(77002)
	pub := newProject(1)
	pub.OwnerID = owner
	pub.GitHubInstallationID = &instA
	require.NoError(t, ps.CreateProject(ctx, pub))

	priv := newProject(2)
	require.NoError(t, ps.CreateProject(ctx, priv))

	all, err := ps.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, all.TotalCount)

	byOwner, err := ps.ListProjects(ctx, store.ProjectFilter{OwnerID: owner}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, byOwner.TotalCount)

	byName, err := ps.ListProjects(ctx, store.ProjectFilter{Name: pub.Name}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, byName.TotalCount)

	byInstA, err := ps.ListProjects(ctx, store.ProjectFilter{GitHubInstallationID: &instA}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, byInstA.TotalCount)
	require.Len(t, byInstA.Items, 1)
	assert.Equal(t, pub.ID, byInstA.Items[0].ID)

	byInstB, err := ps.ListProjects(ctx, store.ProjectFilter{GitHubInstallationID: &instB}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, byInstB.TotalCount)
	assert.Empty(t, byInstB.Items)

	limited, err := ps.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 1})
	require.NoError(t, err)
	assert.Len(t, limited.Items, 1)
	assert.Equal(t, 2, limited.TotalCount)
}

func TestProject_ComputedAgentCount(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	require.NoError(t, ps.CreateProject(ctx, p))
	uid := uuid.MustParse(p.ID)

	for i := 0; i < 3; i++ {
		_, err := ps.client.Agent.Create().
			SetID(uuid.New()).
			SetName("agent").
			SetSlug("agent-" + uuid.NewString()[:8]).
			SetProjectID(uid).
			Save(ctx)
		require.NoError(t, err)
	}

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, got.AgentCount)
}

func TestProject_ProjectTypeLinked(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	require.NoError(t, ps.CreateProject(ctx, p))

	// A contributor with a local path outside ~/.scion/projects/ marks it linked.
	require.NoError(t, ps.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  p.ID,
		BrokerID:   uuid.NewString(),
		BrokerName: "broker-1",
		LocalPath:  "/home/user/code/myrepo/.scion",
		Status:     store.BrokerStatusOnline,
	}))

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ProjectTypeLinked, got.ProjectType)
}

// =============================================================================
// RuntimeBroker
// =============================================================================

func newBroker() *store.RuntimeBroker {
	id := uuid.NewString()
	return &store.RuntimeBroker{
		ID:      id,
		Name:    "broker-" + id[:8],
		Slug:    "broker-" + id[:8],
		Version: "1.0.0",
		Status:  store.BrokerStatusOnline,
	}
}

func TestBroker_CreateGet(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	b := newBroker()
	b.Capabilities = &store.BrokerCapabilities{WebPTY: true, Sync: true}
	b.AutoProvide = true
	require.NoError(t, ps.CreateRuntimeBroker(ctx, b))
	assert.False(t, b.Created.IsZero())

	got, err := ps.GetRuntimeBroker(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, b.Name, got.Name)
	assert.Equal(t, "1.0.0", got.Version)
	assert.Equal(t, store.BrokerStatusOnline, got.Status)
	assert.True(t, got.AutoProvide)
	require.NotNil(t, got.Capabilities)
	assert.True(t, got.Capabilities.WebPTY)
}

func TestBroker_GetByName(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	b := newBroker()
	b.Name = "MyBroker"
	require.NoError(t, ps.CreateRuntimeBroker(ctx, b))

	got, err := ps.GetRuntimeBrokerByName(ctx, "mybroker")
	require.NoError(t, err)
	assert.Equal(t, b.ID, got.ID)

	_, err = ps.GetRuntimeBrokerByName(ctx, "nonexistent")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestSetRuntimeBrokerCreatedByIfEmpty verifies the atomic, never-overwrite
// write primitive the broker-ownership backfill depends on: it must set
// created_by exactly when the row's current value is empty — matching both
// NULL and "" storage, since created_by is an Optional (not Nillable) field
// and either representation can occur — leave any non-empty value
// untouched, and report whether it actually wrote via the applied return
// value, so a caller can distinguish "I set this" from "someone already
// had".
func TestSetRuntimeBrokerCreatedByIfEmpty(t *testing.T) {
	ctx := context.Background()

	t.Run("NULL created_by is set", func(t *testing.T) {
		ps := newTestProjectStore(t)
		b := newBroker() // CreateRuntimeBroker never sets CreatedBy, so this stores NULL
		require.NoError(t, ps.CreateRuntimeBroker(ctx, b))
		require.Empty(t, b.CreatedBy)

		applied, err := ps.SetRuntimeBrokerCreatedByIfEmpty(ctx, b.ID, "user-a")
		require.NoError(t, err)
		assert.True(t, applied)

		got, err := ps.GetRuntimeBroker(ctx, b.ID)
		require.NoError(t, err)
		assert.Equal(t, "user-a", got.CreatedBy)
	})

	t.Run("empty-string created_by is set", func(t *testing.T) {
		ps := newTestProjectStore(t)
		b := newBroker()
		require.NoError(t, ps.CreateRuntimeBroker(ctx, b))
		// Force an explicit empty string, as opposed to NULL, to prove both
		// representations of "unset" are matched.
		_, err := ps.client.RuntimeBroker.UpdateOneID(uuid.MustParse(b.ID)).SetCreatedBy("").Save(ctx)
		require.NoError(t, err)

		applied, err := ps.SetRuntimeBrokerCreatedByIfEmpty(ctx, b.ID, "user-a")
		require.NoError(t, err)
		assert.True(t, applied)

		got, err := ps.GetRuntimeBroker(ctx, b.ID)
		require.NoError(t, err)
		assert.Equal(t, "user-a", got.CreatedBy)
	})

	t.Run("non-empty created_by is left untouched", func(t *testing.T) {
		ps := newTestProjectStore(t)
		b := newBroker()
		b.CreatedBy = "user-existing"
		require.NoError(t, ps.CreateRuntimeBroker(ctx, b))

		applied, err := ps.SetRuntimeBrokerCreatedByIfEmpty(ctx, b.ID, "user-a")
		require.NoError(t, err)
		assert.False(t, applied, "must not overwrite an existing owner")

		got, err := ps.GetRuntimeBroker(ctx, b.ID)
		require.NoError(t, err)
		assert.Equal(t, "user-existing", got.CreatedBy)
	})

	t.Run("missing id is a no-op, not an error", func(t *testing.T) {
		ps := newTestProjectStore(t)

		applied, err := ps.SetRuntimeBrokerCreatedByIfEmpty(ctx, uuid.NewString(), "user-a")
		require.NoError(t, err)
		assert.False(t, applied)
	})

	t.Run("second call on an already-set row is a no-op", func(t *testing.T) {
		ps := newTestProjectStore(t)
		b := newBroker()
		require.NoError(t, ps.CreateRuntimeBroker(ctx, b))

		first, err := ps.SetRuntimeBrokerCreatedByIfEmpty(ctx, b.ID, "user-a")
		require.NoError(t, err)
		require.True(t, first)

		second, err := ps.SetRuntimeBrokerCreatedByIfEmpty(ctx, b.ID, "user-b")
		require.NoError(t, err)
		assert.False(t, second, "the row is no longer empty; a second call must not overwrite it")

		got, err := ps.GetRuntimeBroker(ctx, b.ID)
		require.NoError(t, err)
		assert.Equal(t, "user-a", got.CreatedBy, "the first writer's value must survive")
	})
}

func TestBroker_Update(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	b := newBroker()
	require.NoError(t, ps.CreateRuntimeBroker(ctx, b))

	b.Name = "Renamed"
	b.Version = "2.0.0"
	b.Status = store.BrokerStatusDegraded
	require.NoError(t, ps.UpdateRuntimeBroker(ctx, b))

	got, err := ps.GetRuntimeBroker(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed", got.Name)
	assert.Equal(t, "2.0.0", got.Version)
	assert.Equal(t, store.BrokerStatusDegraded, got.Status)
}

func TestBroker_UpdateBumpsLockVersion(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	b := newBroker()
	require.NoError(t, ps.CreateRuntimeBroker(ctx, b))
	uid := uuid.MustParse(b.ID)

	before, err := ps.client.RuntimeBroker.Get(ctx, uid)
	require.NoError(t, err)

	b.Status = store.BrokerStatusOffline
	require.NoError(t, ps.UpdateRuntimeBroker(ctx, b))

	after, err := ps.client.RuntimeBroker.Get(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, before.LockVersion+1, after.LockVersion, "update must advance the lock_version CAS token")
}

func TestBroker_Heartbeat(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	b := newBroker()
	b.Status = store.BrokerStatusOffline
	require.NoError(t, ps.CreateRuntimeBroker(ctx, b))
	uid := uuid.MustParse(b.ID)
	before, err := ps.client.RuntimeBroker.Get(ctx, uid)
	require.NoError(t, err)

	require.NoError(t, ps.UpdateRuntimeBrokerHeartbeat(ctx, b.ID, store.BrokerStatusOnline))

	got, err := ps.GetRuntimeBroker(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOnline, got.Status)
	assert.False(t, got.LastHeartbeat.IsZero())

	after, err := ps.client.RuntimeBroker.Get(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, before.LockVersion+1, after.LockVersion)
}

func TestBroker_HeartbeatNotFound(t *testing.T) {
	ps := newTestProjectStore(t)
	err := ps.UpdateRuntimeBrokerHeartbeat(context.Background(), uuid.NewString(), store.BrokerStatusOnline)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestBroker_Delete(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	b := newBroker()
	require.NoError(t, ps.CreateRuntimeBroker(ctx, b))
	require.NoError(t, ps.DeleteRuntimeBroker(ctx, b.ID))
	_, err := ps.GetRuntimeBroker(ctx, b.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestBroker_ListFilters(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	online := newBroker()
	online.Status = store.BrokerStatusOnline
	require.NoError(t, ps.CreateRuntimeBroker(ctx, online))

	offline := newBroker()
	offline.Status = store.BrokerStatusOffline
	require.NoError(t, ps.CreateRuntimeBroker(ctx, offline))

	all, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, all.TotalCount)

	byStatus, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{Status: store.BrokerStatusOnline}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, byStatus.TotalCount)

	yes := true
	autoProvide := newBroker()
	autoProvide.AutoProvide = true
	require.NoError(t, ps.CreateRuntimeBroker(ctx, autoProvide))
	byAuto, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{AutoProvide: &yes}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, byAuto.TotalCount)
}

func TestBroker_ListByProject_FlatAutoProvideRequiresExplicitProvider(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	projectID := uuid.NewString()
	require.NoError(t, ps.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "flat-auto-provide-list",
		Slug: "flat-auto-provide-list-" + projectID[:8],
	}))

	// Unlinked flat broker with AutoProvide=true must NOT appear in project-scoped listings.
	unlinkedFlatAuto := newBroker()
	unlinkedFlatAuto.Status = store.BrokerStatusOnline
	unlinkedFlatAuto.AutoProvide = true
	unlinkedFlatAuto.RuntimeTarget = &api.RuntimeTargetDescriptor{
		ID:   "target-unlinked-flat-auto",
		Type: "docker",
	}
	require.NoError(t, ps.CreateRuntimeBroker(ctx, unlinkedFlatAuto))

	// Case 1: project has zero explicit providers -> empty project-scoped list.
	resEmpty, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, resEmpty.TotalCount)
	assert.Empty(t, resEmpty.Items)

	// Unfiltered listing still includes the unlinked flat auto-provide broker (e.g. Add Broker candidates).
	resAll, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, resAll.TotalCount)
	require.Len(t, resAll.Items, 1)
	assert.Equal(t, unlinkedFlatAuto.ID, resAll.Items[0].ID)

	// Unlinked legacy broker with AutoProvide=true continues to appear.
	legacyAuto := newBroker()
	legacyAuto.Status = store.BrokerStatusOnline
	legacyAuto.AutoProvide = true
	require.NoError(t, ps.CreateRuntimeBroker(ctx, legacyAuto))

	resLegacyOnly, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, resLegacyOnly.TotalCount)
	require.Len(t, resLegacyOnly.Items, 1)
	assert.Equal(t, legacyAuto.ID, resLegacyOnly.Items[0].ID)

	// Case 2: explicitly link a second flat auto-provide broker -> both the linked flat
	// broker and the legacy auto-provide broker appear, while unlinkedFlatAuto stays excluded.
	linkedFlatAuto := newBroker()
	linkedFlatAuto.Status = store.BrokerStatusOnline
	linkedFlatAuto.AutoProvide = true
	linkedFlatAuto.RuntimeTarget = &api.RuntimeTargetDescriptor{
		ID:   "target-linked-flat-auto",
		Type: "docker",
	}
	require.NoError(t, ps.CreateRuntimeBroker(ctx, linkedFlatAuto))
	require.NoError(t, ps.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   linkedFlatAuto.ID,
		BrokerName: linkedFlatAuto.Name,
		Status:     store.BrokerStatusOnline,
	}))

	resWithProvider, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, resWithProvider.TotalCount)
	gotIDs := make([]string, 0, len(resWithProvider.Items))
	for _, b := range resWithProvider.Items {
		gotIDs = append(gotIDs, b.ID)
	}
	assert.ElementsMatch(t, []string{legacyAuto.ID, linkedFlatAuto.ID}, gotIDs)
}

func TestProject_ActiveBrokerCount_FlatAutoProvideRequiresExplicitProvider(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	projectID := uuid.NewString()
	require.NoError(t, ps.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "flat-auto-provide-count",
		Slug: "flat-auto-provide-count-" + projectID[:8],
	}))

	// Unlinked online flat auto-provide broker must not inflate ActiveBrokerCount.
	unlinkedFlatAuto := newBroker()
	unlinkedFlatAuto.Status = store.BrokerStatusOnline
	unlinkedFlatAuto.AutoProvide = true
	unlinkedFlatAuto.RuntimeTarget = &api.RuntimeTargetDescriptor{
		ID:   "target-count-unlinked",
		Type: "docker",
	}
	require.NoError(t, ps.CreateRuntimeBroker(ctx, unlinkedFlatAuto))

	got, err := ps.GetProject(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.ActiveBrokerCount)

	// Unlinked online legacy auto-provide broker is counted.
	legacyAuto := newBroker()
	legacyAuto.Status = store.BrokerStatusOnline
	legacyAuto.AutoProvide = true
	require.NoError(t, ps.CreateRuntimeBroker(ctx, legacyAuto))

	got, err = ps.GetProject(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ActiveBrokerCount)

	// Explicitly linking a flat auto-provide broker increments the count by 1 (no double count).
	require.NoError(t, ps.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   unlinkedFlatAuto.ID,
		BrokerName: unlinkedFlatAuto.Name,
		Status:     store.BrokerStatusOnline,
	}))

	got, err = ps.GetProject(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ActiveBrokerCount)
}

// =============================================================================
// ProjectProvider (contributors)
// =============================================================================

func TestProvider_UpsertAndGet(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	projectID := uuid.NewString()
	brokerID := uuid.NewString()
	require.NoError(t, ps.CreateProject(ctx, &store.Project{ID: projectID, Name: "p", Slug: "p-" + projectID[:8]}))

	prov := &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   brokerID,
		BrokerName: "broker-a",
		LocalPath:  "/tmp/a",
		Status:     store.BrokerStatusOffline,
		LinkedBy:   uuid.NewString(),
	}
	require.NoError(t, ps.AddProjectProvider(ctx, prov))
	assert.False(t, prov.LinkedAt.IsZero(), "LinkedAt should be set when LinkedBy present")

	got, err := ps.GetProjectProvider(ctx, projectID, brokerID)
	require.NoError(t, err)
	assert.Equal(t, "broker-a", got.BrokerName)
	assert.Equal(t, "/tmp/a", got.LocalPath)
	assert.Equal(t, store.BrokerStatusOffline, got.Status)

	// Upsert (INSERT OR REPLACE): same (project, broker) updates in place.
	prov2 := &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   brokerID,
		BrokerName: "broker-a-renamed",
		LocalPath:  "/tmp/b",
		Status:     store.BrokerStatusOnline,
	}
	require.NoError(t, ps.AddProjectProvider(ctx, prov2))

	providers, err := ps.GetProjectProviders(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, providers, 1, "upsert must not create a duplicate row")
	assert.Equal(t, "broker-a-renamed", providers[0].BrokerName)
	assert.Equal(t, store.BrokerStatusOnline, providers[0].Status)
}

func TestProvider_RemoveAndStatus(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	projectID := uuid.NewString()
	brokerID := uuid.NewString()
	require.NoError(t, ps.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projectID, BrokerID: brokerID, BrokerName: "b", Status: store.BrokerStatusOffline,
	}))

	require.NoError(t, ps.UpdateProviderStatus(ctx, projectID, brokerID, store.BrokerStatusOnline))
	got, err := ps.GetProjectProvider(ctx, projectID, brokerID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOnline, got.Status)
	assert.False(t, got.LastSeen.IsZero())

	require.NoError(t, ps.RemoveProjectProvider(ctx, projectID, brokerID))
	_, err = ps.GetProjectProvider(ctx, projectID, brokerID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	assert.ErrorIs(t, ps.RemoveProjectProvider(ctx, projectID, brokerID), store.ErrNotFound)
	assert.ErrorIs(t, ps.UpdateProviderStatus(ctx, projectID, brokerID, store.BrokerStatusOnline), store.ErrNotFound)
}

func TestProvider_GetBrokerProjects(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	brokerID := uuid.NewString()
	for i := 0; i < 2; i++ {
		require.NoError(t, ps.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: uuid.NewString(), BrokerID: brokerID, BrokerName: "b", Status: store.BrokerStatusOnline,
		}))
	}
	got, err := ps.GetBrokerProjects(ctx, brokerID)
	require.NoError(t, err)
	assert.Len(t, got, 2)
}

func TestProject_ListByBrokerID(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	p := newProject(1)
	require.NoError(t, ps.CreateProject(ctx, p))
	brokerID := uuid.NewString()
	require.NoError(t, ps.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: p.ID, BrokerID: brokerID, BrokerName: "b", Status: store.BrokerStatusOnline,
	}))
	// A second project with no contributor for this broker.
	require.NoError(t, ps.CreateProject(ctx, newProject(2)))

	res, err := ps.ListProjects(ctx, store.ProjectFilter{BrokerID: brokerID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.TotalCount)
	require.Len(t, res.Items, 1)
	assert.Equal(t, p.ID, res.Items[0].ID)
}

// =============================================================================
// ProjectSyncState
// =============================================================================

func TestSyncState_Upsert(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	projectID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	state := &store.ProjectSyncState{
		ProjectID:     projectID,
		BrokerID:      "", // hub-native, project-wide
		LastSyncTime:  &now,
		LastCommitSHA: "abc123",
		FileCount:     10,
		TotalBytes:    2048,
	}
	require.NoError(t, ps.UpsertProjectSyncState(ctx, state))

	got, err := ps.GetProjectSyncState(ctx, projectID, "")
	require.NoError(t, err)
	assert.Equal(t, "abc123", got.LastCommitSHA)
	assert.Equal(t, 10, got.FileCount)
	assert.Equal(t, int64(2048), got.TotalBytes)
	require.NotNil(t, got.LastSyncTime)

	// Upsert again on the same key updates in place.
	state.FileCount = 20
	state.LastCommitSHA = "def456"
	require.NoError(t, ps.UpsertProjectSyncState(ctx, state))

	states, err := ps.ListProjectSyncStates(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, states, 1)
	assert.Equal(t, 20, states[0].FileCount)
	assert.Equal(t, "def456", states[0].LastCommitSHA)
}

func TestSyncState_PerBroker(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	projectID := uuid.NewString()
	brokerID := uuid.NewString()
	require.NoError(t, ps.UpsertProjectSyncState(ctx, &store.ProjectSyncState{ProjectID: projectID, BrokerID: "", FileCount: 1}))
	require.NoError(t, ps.UpsertProjectSyncState(ctx, &store.ProjectSyncState{ProjectID: projectID, BrokerID: brokerID, FileCount: 2}))

	states, err := ps.ListProjectSyncStates(ctx, projectID)
	require.NoError(t, err)
	assert.Len(t, states, 2)

	perBroker, err := ps.GetProjectSyncState(ctx, projectID, brokerID)
	require.NoError(t, err)
	assert.Equal(t, 2, perBroker.FileCount)
}

func TestSyncState_DeleteAndNotFound(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	projectID := uuid.NewString()
	_, err := ps.GetProjectSyncState(ctx, projectID, "")
	assert.ErrorIs(t, err, store.ErrNotFound)

	require.NoError(t, ps.UpsertProjectSyncState(ctx, &store.ProjectSyncState{ProjectID: projectID, BrokerID: "", FileCount: 1}))
	require.NoError(t, ps.DeleteProjectSyncState(ctx, projectID, ""))
	assert.ErrorIs(t, ps.DeleteProjectSyncState(ctx, projectID, ""), store.ErrNotFound)
}

// TestListProjects_CursorPagination verifies ListProjects honors ListOptions.Cursor
// and enumerates every project across pages with no gaps or duplicates. Before the
// keyset-pagination fix the cursor was ignored and NextCursor was never set, so a
// caller could only ever see the first (default 50-row) page.
func TestListProjects_CursorPagination(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	const total = 125 // more than two pages at pageSize=50
	created := make(map[string]bool, total)
	for i := 0; i < total; i++ {
		p := newProject(i)
		require.NoError(t, ps.CreateProject(ctx, p))
		created[p.ID] = true
	}

	// Use an explicit page size (50) to exercise cursor across multiple pages.
	const pageSize = 50
	first, err := ps.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: pageSize})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(first.Items), pageSize, "page must cap at requested limit")
	assert.NotEmpty(t, first.NextCursor, "more pages exist, so NextCursor must be set")

	// Walking the cursor must enumerate every project exactly once.
	seen := make(map[string]bool, total)
	cursor := ""
	for pages := 0; ; pages++ {
		require.LessOrEqual(t, pages, total, "pagination did not terminate")
		page, err := ps.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: pageSize, Cursor: cursor})
		require.NoError(t, err)
		for _, p := range page.Items {
			require.False(t, seen[p.ID], "duplicate project across pages: %s", p.ID)
			seen[p.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	assert.Len(t, seen, total, "cursor pagination must enumerate every project")
	for id := range created {
		assert.True(t, seen[id], "project missing from pagination: %s", id)
	}
}

// TestListRuntimeBrokers_CursorPagination verifies ListRuntimeBrokers honors
// ListOptions.Cursor and enumerates every broker across pages with no gaps or
// duplicates. Before the keyset-pagination fix, the cursor was silently
// ignored and NextCursor was never set: a caller could only ever see the
// first (default 50-row) page. Brokers are listed newest-first, so the rows
// that fell off permanently were always the oldest ones on any store with
// more than one page's worth of brokers.
func TestListRuntimeBrokers_CursorPagination(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	const total = 125 // more than two pages at pageSize=50
	created := make(map[string]bool, total)
	for i := 0; i < total; i++ {
		b := newBroker()
		require.NoError(t, ps.CreateRuntimeBroker(ctx, b))
		created[b.ID] = true
	}

	// Use an explicit page size (50) to exercise cursor across multiple pages.
	const pageSize = 50
	first, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{Limit: pageSize})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(first.Items), pageSize, "page must cap at requested limit")
	assert.NotEmpty(t, first.NextCursor, "more pages exist, so NextCursor must be set")

	// Walking the cursor must enumerate every broker exactly once.
	seen := make(map[string]bool, total)
	cursor := ""
	for pages := 0; ; pages++ {
		require.LessOrEqual(t, pages, total, "pagination did not terminate")
		page, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{Limit: pageSize, Cursor: cursor})
		require.NoError(t, err)
		for _, b := range page.Items {
			require.False(t, seen[b.ID], "duplicate broker across pages: %s", b.ID)
			seen[b.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	assert.Len(t, seen, total, "cursor pagination must enumerate every broker")
	for id := range created {
		assert.True(t, seen[id], "broker missing from pagination: %s", id)
	}
}

// TestListRuntimeBrokers_CursorPagination_CreatedTiebreak proves the
// (created, id) keyset tiebreaker prevents a skip or duplicate at a page
// boundary when two or more rows share the exact same Created timestamp.
// CreateRuntimeBroker always stamps Created at Save time, so ordinary
// sequential creates essentially never collide — this uses the raw Ent
// client to force an exact collision, since ordering by Created alone (no id
// tiebreaker) can nondeterministically split or duplicate such a group
// across a page boundary.
func TestListRuntimeBrokers_CursorPagination_CreatedTiebreak(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	same := time.Now().UTC().Truncate(time.Second)
	ids := make(map[string]bool, 4)
	for i := 0; i < 4; i++ {
		id := uuid.New()
		name := fmt.Sprintf("tiebreak-broker-%d-%s", i, id.String()[:8])
		_, err := ps.client.RuntimeBroker.Create().
			SetID(id).
			SetName(name).
			SetSlug(name).
			SetCreated(same).
			SetUpdated(same).
			Save(ctx)
		require.NoError(t, err)
		ids[id.String()] = true
	}

	// PageSize=1 forces every one of the four identically-timestamped rows
	// onto its own page — the sharpest possible test of the id tiebreaker:
	// any missing or duplicated row proves Created-only ordering let a row
	// fall across two pages' boundary.
	const pageSize = 1
	seen := make(map[string]bool, 4)
	cursor := ""
	for pages := 0; ; pages++ {
		require.LessOrEqual(t, pages, 8, "pagination did not terminate")
		page, err := ps.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{Limit: pageSize, Cursor: cursor})
		require.NoError(t, err)
		for _, b := range page.Items {
			require.False(t, seen[b.ID], "duplicate broker across pages at Created tiebreak boundary: %s", b.ID)
			seen[b.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	assert.Len(t, seen, len(ids), "every identically-timestamped broker must be enumerated exactly once")
	for id := range ids {
		assert.True(t, seen[id], "broker missing at Created tiebreak boundary: %s", id)
	}
}

// =============================================================================
// AuthorizedProjectIDs fail-closed filter (R1 — LS1 review)
// =============================================================================

// TestProjectStore_AuthorizedProjectIDs verifies that the AuthorizedProjectIDs
// store filter fails closed: empty sets, invalid UUIDs, and nil each behave as
// documented, ensuring scope-aware authorization cannot leak projects.
func TestProjectStore_AuthorizedProjectIDs(t *testing.T) {
	ctx := context.Background()

	setup := func(t *testing.T) (*ProjectStore, string, string) {
		t.Helper()
		ps := newTestProjectStore(t)

		pA := &store.Project{ID: uuid.NewString(), Name: "proj-a", Slug: "proj-a-" + uuid.NewString()[:8]}
		pB := &store.Project{ID: uuid.NewString(), Name: "proj-b", Slug: "proj-b-" + uuid.NewString()[:8]}
		require.NoError(t, ps.CreateProject(ctx, pA))
		require.NoError(t, ps.CreateProject(ctx, pB))

		return ps, pA.ID, pB.ID
	}

	t.Run("nil applies no filter (all projects returned)", func(t *testing.T) {
		ps, _, _ := setup(t)
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			AuthorizedProjectIDs: nil,
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount, "nil AuthorizedProjectIDs must not filter")
	})

	t.Run("empty non-nil returns zero results", func(t *testing.T) {
		ps, _, _ := setup(t)
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			AuthorizedProjectIDs: []string{},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 0, result.TotalCount, "empty AuthorizedProjectIDs must return zero projects")
		assert.Empty(t, result.Items)
	})

	t.Run("valid UUID returns only matching project", func(t *testing.T) {
		ps, projA, _ := setup(t)
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			AuthorizedProjectIDs: []string{projA},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, result.TotalCount, "should return only proj-a")
		require.Len(t, result.Items, 1)
		assert.Equal(t, projA, result.Items[0].ID)
	})

	t.Run("invalid UUID returns zero results (fail closed)", func(t *testing.T) {
		ps, _, _ := setup(t)
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			AuthorizedProjectIDs: []string{"not-a-uuid"},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 0, result.TotalCount, "invalid UUID must fail closed — no projects visible")
		assert.Empty(t, result.Items)
	})

	t.Run("mix of valid and invalid UUIDs returns only valid matches", func(t *testing.T) {
		ps, projA, _ := setup(t)
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			AuthorizedProjectIDs: []string{projA, "garbage"},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, result.TotalCount, "only the valid UUID should match")
		require.Len(t, result.Items, 1)
		assert.Equal(t, projA, result.Items[0].ID)
	})

	t.Run("multiple valid UUIDs returns both projects", func(t *testing.T) {
		ps, projA, projB := setup(t)
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			AuthorizedProjectIDs: []string{projA, projB},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount, "both projects should be returned")
	})
}

// TestProjectStore_AuthorizedProjectIDs_WithTemplateExclusion verifies that
// combining IsTemplate=false (the default project-list template exclusion) with
// AuthorizedProjectIDs returns only authorized non-template projects, even when
// unauthorized projects have non-null or null labels. Runs on SQLite locally
// and against live Postgres in CI (enttest.NewClient) to guard against SQL OR
// precedence regressions in projectLabelNotContains (ptone/scion#8531,
// GoogleCloudPlatform/scion#5105).
func TestProjectStore_AuthorizedProjectIDs_WithTemplateExclusion(t *testing.T) {
	ctx := context.Background()
	ps := newTestProjectStore(t)

	authWithLabels := &store.Project{
		ID:     uuid.NewString(),
		Name:   "auth-with-labels",
		Slug:   "auth-with-labels-" + uuid.NewString()[:8],
		Labels: map[string]string{"env": "prod"},
	}
	authNilLabels := &store.Project{
		ID:   uuid.NewString(),
		Name: "auth-nil-labels",
		Slug: "auth-nil-labels-" + uuid.NewString()[:8],
	}
	foreignWithLabels := &store.Project{
		ID:     uuid.NewString(),
		Name:   "foreign-with-labels",
		Slug:   "foreign-with-labels-" + uuid.NewString()[:8],
		Labels: map[string]string{"env": "prod"},
	}
	foreignNilLabels := &store.Project{
		ID:   uuid.NewString(),
		Name: "foreign-nil-labels",
		Slug: "foreign-nil-labels-" + uuid.NewString()[:8],
	}
	authTemplate := &store.Project{
		ID:     uuid.NewString(),
		Name:   "auth-template",
		Slug:   "auth-template-" + uuid.NewString()[:8],
		Labels: map[string]string{store.LabelTemplate: "true"},
	}
	foreignTemplate := &store.Project{
		ID:     uuid.NewString(),
		Name:   "foreign-template",
		Slug:   "foreign-template-" + uuid.NewString()[:8],
		Labels: map[string]string{store.LabelTemplate: "true"},
	}
	for _, p := range []*store.Project{
		authWithLabels, authNilLabels,
		foreignWithLabels, foreignNilLabels,
		authTemplate, foreignTemplate,
	} {
		require.NoError(t, ps.CreateProject(ctx, p))
	}

	isTemplateFalse := false

	t.Run("member of one project sees only that project", func(t *testing.T) {
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			IsTemplate:           &isTemplateFalse,
			AuthorizedProjectIDs: []string{authWithLabels.ID},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, result.TotalCount)
		require.Len(t, result.Items, 1)
		assert.Equal(t, authWithLabels.ID, result.Items[0].ID)
	})

	t.Run("authorized non-template projects with and without labels returned; template and foreign excluded", func(t *testing.T) {
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			IsTemplate:           &isTemplateFalse,
			AuthorizedProjectIDs: []string{authWithLabels.ID, authNilLabels.ID, authTemplate.ID},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount)
		require.Len(t, result.Items, 2)
		gotIDs := []string{result.Items[0].ID, result.Items[1].ID}
		assert.ElementsMatch(t, []string{authWithLabels.ID, authNilLabels.ID}, gotIDs)
	})

	t.Run("empty authorized set with template exclusion returns zero projects", func(t *testing.T) {
		result, err := ps.ListProjects(ctx, store.ProjectFilter{
			IsTemplate:           &isTemplateFalse,
			AuthorizedProjectIDs: []string{},
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, 0, result.TotalCount)
		assert.Empty(t, result.Items)
	})
}

// TestListProjects_MaxLimit verifies that ListProjects with a Limit exceeding
// 1000 is capped at maxProjectListLimit=1000.
func TestListProjects_MaxLimit(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	// Create 1010 projects — just over the max limit.
	const total = 1010
	for i := 0; i < total; i++ {
		p := &store.Project{
			ID:   uuid.NewString(),
			Name: fmt.Sprintf("proj-%04d", i),
			Slug: fmt.Sprintf("proj-%04d", i),
		}
		require.NoError(t, ps.CreateProject(ctx, p))
	}

	// Requesting a limit above the max (2000) should cap at 1000.
	result, err := ps.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 2000})
	require.NoError(t, err)
	assert.Equal(t, total, result.TotalCount, "TotalCount should reflect all projects")
	assert.Len(t, result.Items, 1000, "Limit>1000 must be capped at maxProjectListLimit=1000")
	assert.NotEmpty(t, result.NextCursor, "more projects exist, so NextCursor must be set")
}

func TestFindEmbeddedBroker_ReturnsLabeledBroker(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	// Create a broker with the embedded label.
	embedded := newBroker()
	embedded.Labels = map[string]string{"scion.io/broker-role": "embedded"}
	require.NoError(t, ps.CreateRuntimeBroker(ctx, embedded))

	got, err := ps.FindEmbeddedBroker(ctx)
	require.NoError(t, err)
	require.NotNil(t, got, "expected FindEmbeddedBroker to return the labeled broker")
	assert.Equal(t, embedded.ID, got.ID)
}

func TestFindEmbeddedBroker_IgnoresUnlabeledBrokers(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	// Create a broker with the embedded label.
	embedded := newBroker()
	embedded.Labels = map[string]string{"scion.io/broker-role": "embedded"}
	require.NoError(t, ps.CreateRuntimeBroker(ctx, embedded))

	// Create a second broker without the label — FindEmbeddedBroker must still
	// return only the first.
	other := newBroker()
	other.Labels = map[string]string{"team": "infra"}
	require.NoError(t, ps.CreateRuntimeBroker(ctx, other))

	got, err := ps.FindEmbeddedBroker(ctx)
	require.NoError(t, err)
	require.NotNil(t, got, "expected exactly one embedded broker")
	assert.Equal(t, embedded.ID, got.ID)
}

func TestFindEmbeddedBroker_NilWhenNone(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	// No brokers at all.
	got, err := ps.FindEmbeddedBroker(ctx)
	require.NoError(t, err)
	assert.Nil(t, got, "expected nil when no embedded broker exists")
}

func TestFindEmbeddedBroker_NilWhenMultiple(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	// Create two brokers with the embedded label — ambiguous, should return nil.
	for i := 0; i < 2; i++ {
		b := newBroker()
		b.Labels = map[string]string{"scion.io/broker-role": "embedded"}
		require.NoError(t, ps.CreateRuntimeBroker(ctx, b))
	}

	got, err := ps.FindEmbeddedBroker(ctx)
	require.NoError(t, err)
	assert.Nil(t, got, "expected nil when multiple embedded brokers exist")
}

func TestFindEmbeddedBroker_IgnoresOwnedRows(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	owned := newBroker()
	owned.Labels = map[string]string{store.BrokerRoleLabel: store.BrokerRoleEmbedded}
	owned.CreatedBy = "user-1"
	require.NoError(t, ps.CreateRuntimeBroker(ctx, owned))

	got, err := ps.FindEmbeddedBroker(ctx)
	require.NoError(t, err)
	assert.Nil(t, got, "a row with a recorded owner is never recovered as the co-located broker")

	hubManaged := newBroker()
	hubManaged.Labels = map[string]string{store.BrokerRoleLabel: store.BrokerRoleEmbedded}
	require.NoError(t, ps.CreateRuntimeBroker(ctx, hubManaged))

	got, err = ps.FindEmbeddedBroker(ctx)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, hubManaged.ID, got.ID)
}

func TestProject_LegacyEmptyGitHubPermissionsReadAsNil(t *testing.T) {
	ps := newTestProjectStore(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "empty object", raw: "{}"},
		{name: "empty fields", raw: `{"contents":"","metadata":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newProject(1)
			require.NoError(t, ps.CreateProject(ctx, p))

			uid, err := uuid.Parse(p.ID)
			require.NoError(t, err)
			require.NoError(t, ps.client.Project.UpdateOneID(uid).SetGithubPermissions(tc.raw).Exec(ctx))

			got, err := ps.GetProject(ctx, p.ID)
			require.NoError(t, err)
			assert.Nil(t, got.GitHubPermissions, "legacy empty github_permissions row must read back as nil")

			listed, err := ps.ListProjects(ctx, store.ProjectFilter{Slug: p.Slug}, store.ListOptions{})
			require.NoError(t, err)
			require.Len(t, listed.Items, 1)
			assert.Nil(t, listed.Items[0].GitHubPermissions, "listed legacy empty github_permissions row must read back as nil")
		})
	}

	t.Run("non-empty preserved", func(t *testing.T) {
		p := newProject(2)
		p.GitHubPermissions = &store.GitHubTokenPermissions{Contents: "read"}
		require.NoError(t, ps.CreateProject(ctx, p))

		got, err := ps.GetProject(ctx, p.ID)
		require.NoError(t, err)
		require.NotNil(t, got.GitHubPermissions)
		assert.Equal(t, store.GitHubTokenPermissions{Contents: "read"}, *got.GitHubPermissions)
	})
}

func seedSystemOneInstances(t *testing.T, is *SystemOneInstanceStore, names ...string) {
	t.Helper()
	ctx := context.Background()
	for _, name := range names {
		err := is.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
			ID:       uuid.NewString(),
			Name:     name,
			Adapter:  "typesafe",
			Model:    "jev-1.14.0",
			Endpoint: "https://api.typesafe.ai",
			Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "sec-" + name},
			Enabled:  true,
		})
		require.NoError(t, err, "seed instance %q", name)
	}
}

func TestProject_SystemOneAllowedInstances(t *testing.T) {
	client := enttest.NewClient(t)
	ps := NewProjectStore(client)
	is := NewSystemOneInstanceStore(client)
	ctx := context.Background()

	p := newProject(1)
	require.NoError(t, ps.CreateProject(ctx, p))

	seedSystemOneInstances(t, is, "typesafe-b", "gemini-a", "zeta-1", "alpha-1", "shared-inst", "keep-me", "other-inst")
	maxNames := make([]string, store.MaxProjectSystemOneInstances)
	for i := range maxNames {
		maxNames[i] = fmt.Sprintf("inst-%03d", i)
	}
	seedSystemOneInstances(t, is, maxNames...)
	seedSystemOneInstances(t, is, "inst-overflow")

	// Empty by default on every new project.
	got, err := ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.NotNil(t, got)

	// Add is idempotent, sorted, and deduplicated; returns before and after snapshots.
	before, got, err := ps.AddProjectSystemOneInstance(ctx, p.ID, "typesafe-b")
	require.NoError(t, err)
	assert.Empty(t, before)
	assert.Equal(t, []string{"typesafe-b"}, got)

	before, got, err = ps.AddProjectSystemOneInstance(ctx, p.ID, "gemini-a")
	require.NoError(t, err)
	assert.Equal(t, []string{"typesafe-b"}, before)
	assert.Equal(t, []string{"gemini-a", "typesafe-b"}, got)

	before, got, err = ps.AddProjectSystemOneInstance(ctx, p.ID, "gemini-a")
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-a", "typesafe-b"}, before)
	assert.Equal(t, []string{"gemini-a", "typesafe-b"}, got)

	// Remove is idempotent.
	before, got, err = ps.RemoveProjectSystemOneInstance(ctx, p.ID, "typesafe-b")
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-a", "typesafe-b"}, before)
	assert.Equal(t, []string{"gemini-a"}, got)

	before, got, err = ps.RemoveProjectSystemOneInstance(ctx, p.ID, "nonexistent")
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-a"}, before)
	assert.Equal(t, []string{"gemini-a"}, got)

	// Set replaces full list with deduplication and sorting.
	before, got, err = ps.SetProjectSystemOneInstances(ctx, p.ID, []string{"zeta-1", "alpha-1", "zeta-1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-a"}, before)
	assert.Equal(t, []string{"alpha-1", "zeta-1"}, got)

	got, err = ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha-1", "zeta-1"}, got)

	// Clearing via Set(nil) empties the list.
	before, got, err = ps.SetProjectSystemOneInstances(ctx, p.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha-1", "zeta-1"}, before)
	assert.Empty(t, got)

	// 64-entry cap enforced atomically inside store for both Set and Add.
	_, got, err = ps.SetProjectSystemOneInstances(ctx, p.ID, maxNames)
	require.NoError(t, err)
	assert.Len(t, got, store.MaxProjectSystemOneInstances)

	// Unknown instance name returns ErrSystemOneInstanceNotFound inside tx.
	_, _, err = ps.AddProjectSystemOneInstance(ctx, p.ID, "does-not-exist")
	assert.ErrorIs(t, err, store.ErrSystemOneInstanceNotFound)
	_, _, err = ps.SetProjectSystemOneInstances(ctx, p.ID, []string{"alpha-1", "does-not-exist"})
	assert.ErrorIs(t, err, store.ErrSystemOneInstanceNotFound)

	// Adding an already-present entry at the cap succeeds idempotently.
	_, got, err = ps.AddProjectSystemOneInstance(ctx, p.ID, "inst-000")
	require.NoError(t, err)
	assert.Len(t, got, store.MaxProjectSystemOneInstances)

	// Adding a 65th distinct entry fails with ErrSystemOneAllowlistLimitExceeded.
	_, _, err = ps.AddProjectSystemOneInstance(ctx, p.ID, "inst-overflow")
	assert.ErrorIs(t, err, store.ErrSystemOneAllowlistLimitExceeded)
	assert.ErrorIs(t, err, store.ErrInvalidInput)

	// Set with 65 distinct entries fails with ErrSystemOneAllowlistLimitExceeded.
	_, _, err = ps.SetProjectSystemOneInstances(ctx, p.ID, append(maxNames, "inst-overflow"))
	assert.ErrorIs(t, err, store.ErrSystemOneAllowlistLimitExceeded)

	// Invalid names fail with ErrInvalidInput.
	_, _, err = ps.AddProjectSystemOneInstance(ctx, p.ID, "INVALID NAME!")
	assert.ErrorIs(t, err, store.ErrInvalidInput)
	_, _, err = ps.RemoveProjectSystemOneInstance(ctx, p.ID, "")
	assert.ErrorIs(t, err, store.ErrInvalidInput)
	_, _, err = ps.SetProjectSystemOneInstances(ctx, p.ID, []string{"valid-1", "Bad_Upper"})
	assert.ErrorIs(t, err, store.ErrInvalidInput)

	// Missing project returns ErrNotFound.
	missingID := uuid.NewString()
	_, err = ps.GetProjectSystemOneInstances(ctx, missingID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, _, err = ps.SetProjectSystemOneInstances(ctx, missingID, []string{"alpha-1"})
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, _, err = ps.AddProjectSystemOneInstance(ctx, missingID, "alpha-1")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, _, err = ps.RemoveProjectSystemOneInstance(ctx, missingID, "alpha-1")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// DeleteSystemOneInstanceByName atomically prunes the named instance across projects.
	p2 := newProject(2)
	p3 := newProject(3)
	require.NoError(t, ps.CreateProject(ctx, p2))
	require.NoError(t, ps.CreateProject(ctx, p3))
	_, _, err = ps.SetProjectSystemOneInstances(ctx, p.ID, []string{"shared-inst", "keep-me"})
	require.NoError(t, err)
	_, _, err = ps.SetProjectSystemOneInstances(ctx, p2.ID, []string{"shared-inst"})
	require.NoError(t, err)
	_, _, err = ps.SetProjectSystemOneInstances(ctx, p3.ID, []string{"other-inst"})
	require.NoError(t, err)

	require.NoError(t, is.DeleteSystemOneInstanceByName(ctx, "shared-inst"))

	got1, err := ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"keep-me"}, got1)
	got2, err := ps.GetProjectSystemOneInstances(ctx, p2.ID)
	require.NoError(t, err)
	assert.Empty(t, got2)
	got3, err := ps.GetProjectSystemOneInstances(ctx, p3.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"other-inst"}, got3)

	// Names > 63 characters are rejected with ErrInvalidInput (rev3-hub nit 5).
	longSlug := "a123456789012345678901234567890123456789012345678901234567890123"
	require.Len(t, longSlug, 64)
	_, _, err = ps.AddProjectSystemOneInstance(ctx, p.ID, longSlug)
	assert.ErrorIs(t, err, store.ErrInvalidInput)

	// Instance name is immutable in UpdateSystemOneInstance so a rename cannot
	// leave an allowlist naming a different instance (rev3-hub O3).
	keepInst, err := is.GetSystemOneInstanceByName(ctx, "keep-me")
	require.NoError(t, err)
	renamed := keepInst.Clone()
	renamed.Name = "keep-me-renamed"
	err = is.UpdateSystemOneInstance(ctx, renamed)
	require.ErrorIs(t, err, store.ErrInvalidInput)
	stillKeep, err := is.GetSystemOneInstance(ctx, keepInst.ID)
	require.NoError(t, err)
	assert.Equal(t, "keep-me", stillKeep.Name)
	gotAfterRenameAttempt, err := ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"keep-me"}, gotAfterRenameAttempt)
}

func TestProject_SystemOneAllowedInstances_ConcurrentAddRemove(t *testing.T) {
	client := enttest.NewClient(t)
	ps := NewProjectStore(client)
	is := NewSystemOneInstanceStore(client)
	ctx := context.Background()

	p := newProject(10)
	require.NoError(t, ps.CreateProject(ctx, p))

	const workers = 16
	for i := 0; i < workers; i++ {
		seedSystemOneInstances(t, is, fmt.Sprintf("conc-inst-%02d", i))
	}
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		name := fmt.Sprintf("conc-inst-%02d", i)
		go func() {
			defer wg.Done()
			_, _, err := ps.AddProjectSystemOneInstance(ctx, p.ID, name)
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	got, err := ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, got, workers, "concurrent adds must not lose updates")

	// Concurrently remove the even-numbered entries; all odd entries must remain.
	errs2 := make(chan error, workers/2)
	for i := 0; i < workers; i += 2 {
		wg.Add(1)
		name := fmt.Sprintf("conc-inst-%02d", i)
		go func() {
			defer wg.Done()
			_, _, err := ps.RemoveProjectSystemOneInstance(ctx, p.ID, name)
			if err != nil {
				errs2 <- err
			}
		}()
	}
	wg.Wait()
	close(errs2)
	for err := range errs2 {
		require.NoError(t, err)
	}

	got, err = ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	var wantOdd []string
	for i := 1; i < workers; i += 2 {
		wantOdd = append(wantOdd, fmt.Sprintf("conc-inst-%02d", i))
	}
	assert.Equal(t, wantOdd, got, "concurrent removes must not lose updates")

	// Concurrent remove + add on the same project must never resurrect the removed name.
	pMix := newProject(11)
	require.NoError(t, ps.CreateProject(ctx, pMix))
	seedSystemOneInstances(t, is, "keep-base", "victim-inst")
	const addWorkers = 12
	for i := 0; i < addWorkers; i++ {
		seedSystemOneInstances(t, is, fmt.Sprintf("mix-add-%02d", i))
	}
	_, _, err = ps.SetProjectSystemOneInstances(ctx, pMix.ID, []string{"keep-base", "victim-inst"})
	require.NoError(t, err)

	mixErrs := make(chan error, addWorkers+1)
	startMix := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-startMix
		_, _, rErr := ps.RemoveProjectSystemOneInstance(ctx, pMix.ID, "victim-inst")
		if rErr != nil {
			mixErrs <- rErr
		}
	}()
	for i := 0; i < addWorkers; i++ {
		wg.Add(1)
		name := fmt.Sprintf("mix-add-%02d", i)
		go func() {
			defer wg.Done()
			<-startMix
			_, _, aErr := ps.AddProjectSystemOneInstance(ctx, pMix.ID, name)
			if aErr != nil {
				mixErrs <- aErr
			}
		}()
	}
	close(startMix)
	wg.Wait()
	close(mixErrs)
	for mErr := range mixErrs {
		require.NoError(t, mErr)
	}
	gotMix, err := ps.GetProjectSystemOneInstances(ctx, pMix.ID)
	require.NoError(t, err)
	assert.NotContains(t, gotMix, "victim-inst", "concurrent adds must not resurrect a concurrently removed instance")
	assert.Contains(t, gotMix, "keep-base")
	for i := 0; i < addWorkers; i++ {
		assert.Contains(t, gotMix, fmt.Sprintf("mix-add-%02d", i))
	}

	// Concurrent adds against the 64-entry cap must enforce the cap atomically.
	pCap := newProject(12)
	require.NoError(t, ps.CreateProject(ctx, pCap))
	base60 := make([]string, store.MaxProjectSystemOneInstances-4)
	for i := range base60 {
		base60[i] = fmt.Sprintf("cap-base-%02d", i)
	}
	seedSystemOneInstances(t, is, base60...)
	const capRacers = 12
	for i := 0; i < capRacers; i++ {
		seedSystemOneInstances(t, is, fmt.Sprintf("cap-race-%02d", i))
	}
	_, _, err = ps.SetProjectSystemOneInstances(ctx, pCap.ID, base60)
	require.NoError(t, err)

	capResults := make(chan error, capRacers)
	startCap := make(chan struct{})
	for i := 0; i < capRacers; i++ {
		wg.Add(1)
		name := fmt.Sprintf("cap-race-%02d", i)
		go func() {
			defer wg.Done()
			<-startCap
			_, _, aErr := ps.AddProjectSystemOneInstance(ctx, pCap.ID, name)
			capResults <- aErr
		}()
	}
	close(startCap)
	wg.Wait()
	close(capResults)

	var okCount, limitCount int
	for rErr := range capResults {
		if rErr == nil {
			okCount++
		} else {
			assert.ErrorIs(t, rErr, store.ErrSystemOneAllowlistLimitExceeded)
			limitCount++
		}
	}
	assert.Equal(t, 4, okCount, "exactly 4 concurrent adds should fit before the 64-entry cap")
	assert.Equal(t, capRacers-4, limitCount, "remaining concurrent adds must fail with ErrSystemOneAllowlistLimitExceeded")
	gotCap, err := ps.GetProjectSystemOneInstances(ctx, pCap.ID)
	require.NoError(t, err)
	assert.Len(t, gotCap, store.MaxProjectSystemOneInstances)
}

func TestProject_SystemOneAllowedInstances_AtomicDeletePruneFaultRollback(t *testing.T) {
	client := enttest.NewClient(t)
	ps := NewProjectStore(client)
	is := NewSystemOneInstanceStore(client)
	ctx := context.Background()

	p := newProject(20)
	require.NoError(t, ps.CreateProject(ctx, p))

	instID := uuid.NewString()
	require.NoError(t, is.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       instID,
		Name:     "fault-inst",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "sec-fault"},
		Enabled:  true,
	}))
	_, _, err := ps.AddProjectSystemOneInstance(ctx, p.ID, "fault-inst")
	require.NoError(t, err)

	// 1. Fault-injected prune failure rolls back the entire transaction:
	//    instance row stays in place (not orphaned), allowlist stays intact.
	prevHook := systemOnePruneFaultHook
	t.Cleanup(func() { systemOnePruneFaultHook = prevHook })
	systemOnePruneFaultHook = func(_ context.Context, _ string) error {
		return fmt.Errorf("injected prune failure")
	}

	err = is.DeleteSystemOneInstance(ctx, instID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injected prune failure")

	stillExists, err := is.GetSystemOneInstance(ctx, instID)
	require.NoError(t, err, "instance must remain when delete+prune rolls back")
	assert.Equal(t, "fault-inst", stillExists.Name)

	gotBeforeRetry, err := ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"fault-inst"}, gotBeforeRetry)

	// 2. Clear fault and retry delete: both instance and allowlist entry are removed atomically.
	systemOnePruneFaultHook = nil
	require.NoError(t, is.DeleteSystemOneInstance(ctx, instID))

	_, err = is.GetSystemOneInstance(ctx, instID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	gotAfterDelete, err := ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, gotAfterDelete, "atomic delete must prune allowlist entry")

	// 3. Recreate an instance with the same name: project allowlist MUST remain empty.
	require.NoError(t, is.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID:       uuid.NewString(),
		Name:     "fault-inst",
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "sec-fault-2"},
		Enabled:  true,
	}))
	gotAfterRecreate, err := ps.GetProjectSystemOneInstances(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, gotAfterRecreate, "recreated same-name instance must NOT be silently authorized")
}

func TestProject_SystemOneAllowedInstances_AddVsDeleteRace(t *testing.T) {
	client := enttest.NewClient(t)
	ps := NewProjectStore(client)
	is := NewSystemOneInstanceStore(client)
	ctx := context.Background()

	p := newProject(21)
	require.NoError(t, ps.CreateProject(ctx, p))

	for iter := 0; iter < 10; iter++ {
		name := fmt.Sprintf("race-del-inst-%02d", iter)
		instID := uuid.NewString()
		require.NoError(t, is.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
			ID:       instID,
			Name:     name,
			Adapter:  "typesafe",
			Model:    "jev-1.14.0",
			Endpoint: "https://api.typesafe.ai",
			Auth:     store.SystemOneInstanceAuth{Kind: store.SystemOneAuthKindAPIKey, SecretName: "sec-" + name},
			Enabled:  true,
		}))

		start := make(chan struct{})
		var wg sync.WaitGroup
		var delErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			delErr = is.DeleteSystemOneInstance(ctx, instID)
		}()

		const adders = 4
		addErrs := make([]error, adders)
		for a := 0; a < adders; a++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, _, addErrs[idx] = ps.AddProjectSystemOneInstance(ctx, p.ID, name)
			}(a)
		}
		close(start)
		wg.Wait()

		require.NoError(t, delErr, "iter %d: delete must succeed", iter)
		for _, aErr := range addErrs {
			if aErr != nil {
				assert.ErrorIs(t, aErr, store.ErrSystemOneInstanceNotFound, "iter %d: concurrent add after delete must fail with ErrSystemOneInstanceNotFound", iter)
			}
		}

		// After delete commits, no orphan entry may exist in the project's allowlist.
		got, err := ps.GetProjectSystemOneInstances(ctx, p.ID)
		require.NoError(t, err)
		assert.NotContains(t, got, name, "iter %d: add-vs-delete race must never leave an orphan allowlist entry", iter)
	}
}

func TestProjectStore_UpdateProjectSettings_CAS(t *testing.T) {
	client := enttest.NewClient(t)
	ps := NewProjectStore(client)
	ctx := context.Background()

	p := newProject(22)
	require.NoError(t, ps.CreateProject(ctx, p))

	got, err := ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.SettingsRevision)

	// Matching expectedRevision increments revision and updates annotations.
	rev1 := int64(1)
	updated, err := ps.UpdateProjectSettings(ctx, p.ID, map[string]string{"scion.io/default-template": "t1"}, &rev1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), updated.SettingsRevision)
	assert.Equal(t, "t1", updated.Annotations["scion.io/default-template"])

	// Stale expectedRevision returns ErrRevisionConflict and leaves annotations unchanged.
	_, err = ps.UpdateProjectSettings(ctx, p.ID, map[string]string{"scion.io/default-template": "stale"}, &rev1)
	assert.ErrorIs(t, err, store.ErrRevisionConflict)
	got, err = ps.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), got.SettingsRevision)
	assert.Equal(t, "t1", got.Annotations["scion.io/default-template"])

	// Nil expectedRevision skips CAS and still increments revision.
	updated, err = ps.UpdateProjectSettings(ctx, p.ID, map[string]string{"scion.io/default-template": "t2"}, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(3), updated.SettingsRevision)
	assert.Equal(t, "t2", updated.Annotations["scion.io/default-template"])

	// Nonexistent project returns ErrNotFound.
	_, err = ps.UpdateProjectSettings(ctx, uuid.NewString(), map[string]string{}, &rev1)
	assert.ErrorIs(t, err, store.ErrNotFound)
}
