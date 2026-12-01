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

package entadapter_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestProjectGitSSHKeyStore_CRUDAndCAS(t *testing.T) {
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID:   uuid.NewString(),
		Name: "SSH Key Project",
		Slug: "ssh-key-proj-" + uuid.NewString()[:8],
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	// Initially missing.
	_, err := cs.GetProjectGitSSHKey(ctx, proj.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, cs.DeleteProjectGitSSHKey(ctx, proj.ID), store.ErrNotFound)

	// Invalid inputs.
	_, err = cs.CreateProjectGitSSHKey(ctx, nil)
	assert.ErrorIs(t, err, store.ErrInvalidInput)
	_, err = cs.CreateProjectGitSSHKey(ctx, &store.ProjectGitSSHKey{ProjectID: "not-a-uuid"})
	assert.ErrorIs(t, err, store.ErrInvalidInput)
	_, err = cs.CreateProjectGitSSHKey(ctx, &store.ProjectGitSSHKey{
		ProjectID:   uuid.NewString(), // non-existent project
		PublicKey:   "ssh-ed25519 AAAA",
		Fingerprint: "SHA256:abc",
		KeyType:     "ssh-ed25519",
	})
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Create version 1.
	created, err := cs.CreateProjectGitSSHKey(ctx, &store.ProjectGitSSHKey{
		ProjectID:   proj.ID,
		PublicKey:   "ssh-ed25519 AAAAkey1",
		Fingerprint: "SHA256:fp1",
		KeyType:     "ssh-ed25519",
		CreatedBy:   "user-1",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, created.Version)
	assert.Equal(t, 1, created.KeyVersion)
	assert.Equal(t, proj.ID, created.ProjectID)
	assert.Equal(t, "ssh-ed25519 AAAAkey1", created.PublicKey)
	assert.Equal(t, "SHA256:fp1", created.Fingerprint)
	assert.Equal(t, "ssh-ed25519", created.KeyType)
	assert.Equal(t, "user-1", created.CreatedBy)
	assert.Nil(t, created.RotatedAt)

	// Duplicate create fails with ErrAlreadyExists.
	_, err = cs.CreateProjectGitSSHKey(ctx, &store.ProjectGitSSHKey{
		ProjectID:   proj.ID,
		PublicKey:   "ssh-ed25519 AAAAkey2",
		Fingerprint: "SHA256:fp2",
		KeyType:     "ssh-ed25519",
	})
	assert.ErrorIs(t, err, store.ErrAlreadyExists)

	// Rotate with wrong expected_version -> ErrVersionConflict.
	_, err = cs.UpdateProjectGitSSHKeyCAS(ctx, proj.ID, 99, &store.ProjectGitSSHKey{
		PublicKey:   "ssh-ed25519 AAAAkey2",
		Fingerprint: "SHA256:fp2",
		KeyType:     "ssh-ed25519",
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Rotate with matching expected_version=1 -> version=2, RotatedAt set.
	rotated, err := cs.UpdateProjectGitSSHKeyCAS(ctx, proj.ID, 1, &store.ProjectGitSSHKey{
		PublicKey:   "ssh-ed25519 AAAAkey2",
		Fingerprint: "SHA256:fp2",
		KeyType:     "ssh-ed25519",
	})
	require.NoError(t, err)
	assert.Equal(t, 2, rotated.Version)
	assert.Equal(t, 2, rotated.KeyVersion)
	assert.Equal(t, "SHA256:fp2", rotated.Fingerprint)
	assert.NotNil(t, rotated.RotatedAt)

	// Update known_hosts with stale version=1 -> ErrVersionConflict.
	_, err = cs.UpdateProjectGitSSHKnownHostsCAS(ctx, proj.ID, 1, "git.example.com ssh-ed25519 AAAA", store.SSHKnownHostsSourcePinned)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Update known_hosts with matching version=2 -> version=3.
	pinned, err := cs.UpdateProjectGitSSHKnownHostsCAS(ctx, proj.ID, 2, "git.example.com ssh-ed25519 AAAA", store.SSHKnownHostsSourcePinned)
	require.NoError(t, err)
	assert.Equal(t, 3, pinned.Version)
	assert.Equal(t, 2, pinned.KeyVersion, "known_hosts update must not bump key_version")
	assert.Equal(t, "git.example.com ssh-ed25519 AAAA", pinned.KnownHosts)
	assert.Equal(t, store.SSHKnownHostsSourcePinned, pinned.KnownHostsSource)

	// Delete removes the row.
	require.NoError(t, cs.DeleteProjectGitSSHKey(ctx, proj.ID))
	_, err = cs.GetProjectGitSSHKey(ctx, proj.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestProjectGitSSHKeyStore_CascadeOnProjectDelete(t *testing.T) {
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID:   uuid.NewString(),
		Name: "Cascade SSH Key Project",
		Slug: "cascade-ssh-key-" + uuid.NewString()[:8],
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	_, err := cs.CreateProjectGitSSHKey(ctx, &store.ProjectGitSSHKey{
		ProjectID:   proj.ID,
		PublicKey:   "ssh-ed25519 AAAAcascade",
		Fingerprint: "SHA256:cascade",
		KeyType:     "ssh-ed25519",
	})
	require.NoError(t, err)

	require.NoError(t, cs.DeleteProject(ctx, proj.ID))

	_, err = cs.GetProjectGitSSHKey(ctx, proj.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}
