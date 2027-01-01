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

package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerownership"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newLegacyLinkMigrationTestStore(t *testing.T) store.Store {
	t.Helper()
	dsn := fmt.Sprintf("file:legacylinkmigtest%d?mode=memory&cache=shared", time.Now().UnixNano())
	client, err := entc.OpenSQLite(dsn, entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	s := entadapter.NewCompositeStore(client)
	require.NoError(t, s.Migrate(context.Background()))
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestRunLegacyEmbeddedBrokerLinksMigration_OnceAndRespectsLaterUnlink(t *testing.T) {
	ctx := context.Background()
	s := newLegacyLinkMigrationTestStore(t)

	legacy := &store.RuntimeBroker{
		ID:     uuid.New().String(),
		Name:   "legacy-gke",
		Slug:   "legacy-gke",
		Status: store.BrokerStatusOffline,
		Labels: map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, legacy))

	flat := &store.RuntimeBroker{
		ID:            uuid.New().String(),
		Name:          "flat-gke",
		Slug:          "flat-gke",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "k8s-gke-1", Type: "kubernetes", DisplayName: "GKE"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, flat))

	proj := &store.Project{
		ID:                     uuid.New().String(),
		Name:                   "existing-proj",
		Slug:                   "existing-proj",
		DefaultRuntimeBrokerID: legacy.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOffline,
		LinkedBy:   "auto-provide",
	}))

	runLegacyEmbeddedBrokerLinksMigration(ctx, s, []string{flat.ID})

	// Link and default migrated; marker written.
	prov, err := s.GetProjectProvider(ctx, proj.ID, flat.ID)
	require.NoError(t, err)
	assert.Empty(t, prov.LinkedBy)
	gotProj, err := s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, flat.ID, gotProj.DefaultRuntimeBrokerID)
	done, err := IsMigrationComplete(ctx, s, MigrationLegacyEmbeddedBrokerLinks)
	require.NoError(t, err)
	assert.True(t, done)

	// Explicit admin/owner unlink must not be undone on a subsequent boot.
	require.NoError(t, s.RemoveProjectProvider(ctx, proj.ID, flat.ID))
	runLegacyEmbeddedBrokerLinksMigration(ctx, s, []string{flat.ID})
	_, err = s.GetProjectProvider(ctx, proj.ID, flat.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestRunLegacyEmbeddedBrokerLinksMigration_SkipsAmbiguousMultiTargetAndCloudRun(t *testing.T) {
	ctx := context.Background()
	s := newLegacyLinkMigrationTestStore(t)

	legacy := &store.RuntimeBroker{
		ID:     uuid.New().String(),
		Name:   "legacy-emb",
		Slug:   "legacy-emb",
		Status: store.BrokerStatusOffline,
		Labels: map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, legacy))

	flatA := &store.RuntimeBroker{
		ID:            uuid.New().String(),
		Name:          "flat-k8s",
		Slug:          "flat-k8s",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "k8s-a", Type: "kubernetes", DisplayName: "K8s"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	flatB := &store.RuntimeBroker{
		ID:            uuid.New().String(),
		Name:          "flat-docker",
		Slug:          "flat-docker",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "docker-b", Type: "docker", DisplayName: "Docker"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	flatCR := &store.RuntimeBroker{
		ID:            uuid.New().String(),
		Name:          "flat-cloudrun",
		Slug:          "flat-cloudrun",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "cr-c", Type: "cloudrun", DisplayName: "Cloud Run"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	for _, b := range []*store.RuntimeBroker{flatA, flatB, flatCR} {
		require.NoError(t, s.CreateRuntimeBroker(ctx, b))
	}

	proj := &store.Project{
		ID:                     uuid.New().String(),
		Name:                   "multi-proj",
		Slug:                   "multi-proj",
		DefaultRuntimeBrokerID: legacy.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOffline,
	}))

	// Cloud Run only: skipped, no links, no marker.
	runLegacyEmbeddedBrokerLinksMigration(ctx, s, []string{flatCR.ID})
	_, err := s.GetProjectProvider(ctx, proj.ID, flatCR.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	done, err := IsMigrationComplete(ctx, s, MigrationLegacyEmbeddedBrokerLinks)
	require.NoError(t, err)
	assert.False(t, done)

	// Multiple eligible targets: skipped, no links, no marker.
	runLegacyEmbeddedBrokerLinksMigration(ctx, s, []string{flatA.ID, flatB.ID})
	_, err = s.GetProjectProvider(ctx, proj.ID, flatA.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetProjectProvider(ctx, proj.ID, flatB.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	done, err = IsMigrationComplete(ctx, s, MigrationLegacyEmbeddedBrokerLinks)
	require.NoError(t, err)
	assert.False(t, done)
}

func TestRunLegacyEmbeddedBrokerLinksMigration_RetiresOnlineLegacyBrokerEvenAfterMarker(t *testing.T) {
	ctx := context.Background()
	s := newLegacyLinkMigrationTestStore(t)

	legacy := &store.RuntimeBroker{
		ID:              uuid.New().String(),
		Name:            "legacy-docker",
		Slug:            "legacy-docker",
		Status:          store.BrokerStatusOnline,
		ConnectionState: "connected",
		AutoProvide:     true,
		Labels:          map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, legacy))

	flat := &store.RuntimeBroker{
		ID:            uuid.New().String(),
		Name:          "Local Docker",
		Slug:          "local-docker",
		Status:        store.BrokerStatusOnline,
		AutoProvide:   true,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "docker-1", Type: "docker", DisplayName: "Docker"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, flat))

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "already-migrated-proj",
		Slug: "already-migrated-proj",
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOnline,
		LinkedBy:   "auto-provide",
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   flat.ID,
		BrokerName: flat.Name,
		Status:     store.BrokerStatusOnline,
	}))

	// Simulate a Hub that ran link migration on an earlier release before
	// legacy broker retirement existed.
	require.NoError(t, MarkMigrationComplete(ctx, s, MigrationLegacyEmbeddedBrokerLinks, 0))

	runLegacyEmbeddedBrokerLinksMigration(ctx, s, []string{flat.ID})

	gotLegacy, err := s.GetRuntimeBroker(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOffline, gotLegacy.Status)
	assert.Equal(t, "disconnected", gotLegacy.ConnectionState)
	assert.False(t, gotLegacy.AutoProvide)

	gotLegacyProv, err := s.GetProjectProvider(ctx, proj.ID, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOffline, gotLegacyProv.Status)
}
