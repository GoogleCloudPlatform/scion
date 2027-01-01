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

package brokerownership_test

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerownership"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (h *harness) createProject(name, defaultBrokerID string) *store.Project {
	h.t.Helper()
	p := &store.Project{
		ID:                     uuid.New().String(),
		Name:                   name,
		Slug:                   name + "-" + uuid.New().String()[:8],
		DefaultRuntimeBrokerID: defaultBrokerID,
	}
	require.NoError(h.t, h.store.CreateProject(h.ctx, p))
	return p
}

func (h *harness) createBroker(b *store.RuntimeBroker) *store.RuntimeBroker {
	h.t.Helper()
	if b.ID == "" {
		b.ID = uuid.New().String()
	}
	if b.Slug == "" {
		b.Slug = b.Name + "-" + b.ID[:8]
	}
	require.NoError(h.t, h.store.CreateRuntimeBroker(h.ctx, b))
	got, err := h.store.GetRuntimeBroker(h.ctx, b.ID)
	require.NoError(h.t, err)
	return got
}

func TestMigrateLegacyEmbeddedLinks_MigratesLinksAndDefaults_PreservesIsolation(t *testing.T) {
	h := newHarness(t)

	legacy := h.createBroker(&store.RuntimeBroker{
		Name:   "gke-embedded",
		Status: store.BrokerStatusOffline,
		Labels: map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})
	remote := h.createBroker(&store.RuntimeBroker{
		Name:      "remote-worker",
		Status:    store.BrokerStatusOnline,
		CreatedBy: "user-alice",
		Labels:    map[string]string{brokerownership.LabelBrokerRole: "remote"},
	})
	flat := h.createBroker(&store.RuntimeBroker{
		Name:          "gke-flat",
		Status:        store.BrokerStatusOnline,
		LastHeartbeat: time.Now().UTC().Truncate(time.Second),
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "k8s-target-1", Type: "kubernetes", DisplayName: "GKE"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})

	// Project A: linked to legacy embedded broker, default = legacy.
	projA := h.createProject("proj-a", legacy.ID)
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  projA.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		LocalPath:  "/srv/proj-a",
		Status:     store.BrokerStatusOffline,
		LinkedBy:   "auto-provide",
	}))

	// Project B: linked to both legacy embedded and remote, default = remote.
	projB := h.createProject("proj-b", remote.ID)
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  projB.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOffline,
		LinkedBy:   "auto-provide",
	}))
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  projB.ID,
		BrokerID:   remote.ID,
		BrokerName: remote.Name,
		Status:     store.BrokerStatusOnline,
		LinkedBy:   "user-alice",
	}))

	// Project C: linked ONLY to remote broker (must remain untouched).
	projC := h.createProject("proj-c", remote.ID)
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  projC.ID,
		BrokerID:   remote.ID,
		BrokerName: remote.Name,
		Status:     store.BrokerStatusOnline,
		LinkedBy:   "user-alice",
	}))

	// Project D: unlinked project (must remain untouched).
	projD := h.createProject("proj-d", "")

	res, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerownership.FlatLinkSkipNone, res.SkippedReason)
	assert.Equal(t, []string{legacy.ID}, res.LegacyBrokerIDs)
	assert.Equal(t, 2, res.Migrated)
	assert.Equal(t, 0, res.AlreadyLinked)
	assert.Equal(t, 1, res.DefaultsUpdated)

	// Project A: now linked to flat with empty LinkedBy and preserved LocalPath, default updated to flat.
	provA, err := h.store.GetProjectProvider(h.ctx, projA.ID, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, flat.Name, provA.BrokerName)
	assert.Equal(t, "/srv/proj-a", provA.LocalPath)
	assert.Equal(t, store.BrokerStatusOnline, provA.Status)
	assert.Empty(t, provA.LinkedBy, "migrated link must never carry auto-provide or user LinkedBy")
	gotA, err := h.store.GetProject(h.ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, flat.ID, gotA.DefaultRuntimeBrokerID)

	// Project B: now linked to flat with empty LinkedBy, default kept as remote.
	provB, err := h.store.GetProjectProvider(h.ctx, projB.ID, flat.ID)
	require.NoError(t, err)
	assert.Empty(t, provB.LinkedBy)
	gotB, err := h.store.GetProject(h.ctx, projB.ID)
	require.NoError(t, err)
	assert.Equal(t, remote.ID, gotB.DefaultRuntimeBrokerID)

	// Project C and Project D: untouched (per-project isolation).
	_, err = h.store.GetProjectProvider(h.ctx, projC.ID, flat.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = h.store.GetProjectProvider(h.ctx, projD.ID, flat.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestMigrateLegacyEmbeddedLinks_IdempotentAndPreservesExistingLink(t *testing.T) {
	h := newHarness(t)

	legacy := h.createBroker(&store.RuntimeBroker{
		Name:   "legacy-emb",
		Status: store.BrokerStatusOffline,
		Labels: map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})
	flat := h.createBroker(&store.RuntimeBroker{
		Name:          "flat-emb",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "k8s-target-2", Type: "kubernetes", DisplayName: "GKE"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})

	proj := h.createProject("proj-idempotent", legacy.ID)
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOffline,
	}))
	// Pre-existing explicit link on flat broker must not be overwritten.
	projPrelinked := h.createProject("proj-prelinked", legacy.ID)
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  projPrelinked.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOffline,
	}))
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  projPrelinked.ID,
		BrokerID:   flat.ID,
		BrokerName: flat.Name,
		Status:     store.BrokerStatusOnline,
		LinkedBy:   "admin-user-1",
	}))

	first, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, first.Migrated)
	assert.Equal(t, 1, first.AlreadyLinked)
	assert.Equal(t, 2, first.DefaultsUpdated)

	// Existing explicit link kept its original LinkedBy.
	preProv, err := h.store.GetProjectProvider(h.ctx, projPrelinked.ID, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, "admin-user-1", preProv.LinkedBy)

	// Second run is a clean idempotent no-op.
	second, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, second.Migrated)
	assert.Equal(t, 2, second.AlreadyLinked)
	assert.Equal(t, 0, second.DefaultsUpdated)
}

func TestMigrateLegacyEmbeddedLinks_FreshInstallNoOp(t *testing.T) {
	h := newHarness(t)

	flat := h.createBroker(&store.RuntimeBroker{
		Name:          "fresh-flat-emb",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "k8s-fresh", Type: "kubernetes", DisplayName: "GKE"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})
	proj := h.createProject("fresh-proj", "")

	res, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerownership.FlatLinkSkipNoLegacyEmbeddedBroker, res.SkippedReason)
	assert.Equal(t, 0, res.Migrated)
	_, err = h.store.GetProjectProvider(h.ctx, proj.ID, flat.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestMigrateLegacyEmbeddedLinks_ExcludesNonEmbeddedRemoteAndOwnedBrokers(t *testing.T) {
	h := newHarness(t)

	// Non-embedded legacy brokers (remote, unlabeled, or user-owned even with embedded label) must be ignored.
	remoteLegacy := h.createBroker(&store.RuntimeBroker{
		Name:   "embedded", // misleading name: must never match by name
		Status: store.BrokerStatusOffline,
		Labels: map[string]string{brokerownership.LabelBrokerRole: "remote"},
	})
	unlabeledLegacy := h.createBroker(&store.RuntimeBroker{
		Name:   "co-located",
		Status: store.BrokerStatusOffline,
	})
	ownedSpoofedLegacy := h.createBroker(&store.RuntimeBroker{
		Name:      "spoofed-embedded",
		Status:    store.BrokerStatusOffline,
		CreatedBy: "user-mallory",
		Labels:    map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})

	flat := h.createBroker(&store.RuntimeBroker{
		Name:          "real-flat-emb",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "k8s-target-3", Type: "kubernetes", DisplayName: "GKE"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})

	for i, src := range []*store.RuntimeBroker{remoteLegacy, unlabeledLegacy, ownedSpoofedLegacy} {
		p := h.createProject("isolated-"+src.Name, src.ID)
		require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
			ProjectID:  p.ID,
			BrokerID:   src.ID,
			BrokerName: src.Name,
			Status:     store.BrokerStatusOffline,
		}), "case %d", i)
	}

	res, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerownership.FlatLinkSkipNoLegacyEmbeddedBroker, res.SkippedReason)
	assert.Empty(t, res.LegacyBrokerIDs)
	assert.Equal(t, 0, res.Migrated)

	// Target must also be strictly embedded, ownerless, and flat: refuse remote or user-owned flat targets.
	remoteFlat := h.createBroker(&store.RuntimeBroker{
		Name:          "remote-flat",
		Status:        store.BrokerStatusOnline,
		CreatedBy:     "user-bob",
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "k8s-remote", Type: "kubernetes", DisplayName: "Remote"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: "remote"},
	})
	realLegacy := h.createBroker(&store.RuntimeBroker{
		Name:   "real-legacy-emb",
		Status: store.BrokerStatusOffline,
		Labels: map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})
	proj := h.createProject("proj-for-real-legacy", realLegacy.ID)
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   realLegacy.ID,
		BrokerName: realLegacy.Name,
		Status:     store.BrokerStatusOffline,
	}))

	resRemoteTarget, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, remoteFlat.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerownership.FlatLinkSkipTargetInvalid, resRemoteTarget.SkippedReason)
	assert.Equal(t, 0, resRemoteTarget.Migrated)
	_, err = h.store.GetProjectProvider(h.ctx, proj.ID, remoteFlat.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Never match target by broker name.
	resByName, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, flat.Name)
	require.NoError(t, err)
	assert.Equal(t, brokerownership.FlatLinkSkipTargetInvalid, resByName.SkippedReason)
	assert.Equal(t, 0, resByName.Migrated)
}

func TestMigrateLegacyEmbeddedLinks_ExcludesCloudRunFlatTargetToPreventSilentProviderGrant(t *testing.T) {
	h := newHarness(t)

	legacy := h.createBroker(&store.RuntimeBroker{
		Name:   "legacy-emb",
		Status: store.BrokerStatusOffline,
		Labels: map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})
	cloudRunFlat := h.createBroker(&store.RuntimeBroker{
		Name:          "flat-cr-emb",
		Status:        store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "cr-target-1", Type: "cloudrun", DisplayName: "Cloud Run"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})
	proj := h.createProject("proj-cr", legacy.ID)
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOffline,
	}))

	res, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, cloudRunFlat.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerownership.FlatLinkSkipCloudRunTargetExcluded, res.SkippedReason)
	assert.Equal(t, 0, res.Migrated)
	assert.Equal(t, 0, res.DefaultsUpdated)

	_, err = h.store.GetProjectProvider(h.ctx, proj.ID, cloudRunFlat.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	gotProj, err := h.store.GetProject(h.ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, legacy.ID, gotProj.DefaultRuntimeBrokerID)
}

func TestMigrateLegacyEmbeddedLinks_RetiresOnlineLegacyEmbeddedBroker(t *testing.T) {
	h := newHarness(t)

	hubID := "hub-instance-1"
	legacy := h.createBroker(&store.RuntimeBroker{
		Name:            "legacy-colocated",
		Status:          store.BrokerStatusOnline,
		ConnectionState: "connected",
		AutoProvide:     true,
		ConnectedHubID:  &hubID,
		Labels:          map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})
	remote := h.createBroker(&store.RuntimeBroker{
		Name:            "remote-online",
		Status:          store.BrokerStatusOnline,
		ConnectionState: "connected",
		AutoProvide:     true,
		CreatedBy:       "user-admin",
		Labels:          map[string]string{brokerownership.LabelBrokerRole: "remote"},
	})
	flat := h.createBroker(&store.RuntimeBroker{
		Name:          "Local Docker",
		Status:        store.BrokerStatusOnline,
		AutoProvide:   true,
		LastHeartbeat: time.Now().UTC().Truncate(time.Second),
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "docker-target-1", Type: "docker", DisplayName: "Docker"},
		Labels:        map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	})

	// Single-node project with no explicit DefaultRuntimeBrokerID (relies on
	// single-broker auto-selection) and an online provider row for legacy.
	proj := h.createProject("single-node-proj", "")
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOnline,
		LinkedBy:   "auto-provide",
	}))
	require.NoError(t, h.store.AddProjectProvider(h.ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   remote.ID,
		BrokerName: remote.Name,
		Status:     store.BrokerStatusOnline,
		LinkedBy:   "user-admin",
	}))

	res, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerownership.FlatLinkSkipNone, res.SkippedReason)
	assert.Equal(t, 1, res.Migrated)
	assert.Equal(t, 1, res.RetiredBrokers)
	assert.Equal(t, 1, res.RetiredProviders)

	// Legacy embedded broker is retired: offline, disconnected, AutoProvide off,
	// affinity cleared, and its project provider row marked offline.
	gotLegacy, err := h.store.GetRuntimeBroker(h.ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOffline, gotLegacy.Status)
	assert.Equal(t, "disconnected", gotLegacy.ConnectionState)
	assert.False(t, gotLegacy.AutoProvide)
	assert.Nil(t, gotLegacy.ConnectedHubID)

	gotLegacyProv, err := h.store.GetProjectProvider(h.ctx, proj.ID, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOffline, gotLegacyProv.Status)

	// Flat embedded broker is linked online.
	gotFlatProv, err := h.store.GetProjectProvider(h.ctx, proj.ID, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOnline, gotFlatProv.Status)

	// Remote/user-owned broker is untouched.
	gotRemote, err := h.store.GetRuntimeBroker(h.ctx, remote.ID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOnline, gotRemote.Status)
	assert.True(t, gotRemote.AutoProvide)
	gotRemoteProv, err := h.store.GetProjectProvider(h.ctx, proj.ID, remote.ID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOnline, gotRemoteProv.Status)

	// Repeat run is idempotent with zero additional retirement writes.
	res2, err := brokerownership.MigrateLegacyEmbeddedLinks(h.ctx, h.store, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, brokerownership.FlatLinkSkipNone, res2.SkippedReason)
	assert.Equal(t, 0, res2.Migrated)
	assert.Equal(t, 1, res2.AlreadyLinked)
	assert.Equal(t, 0, res2.RetiredBrokers)
	assert.Equal(t, 0, res2.RetiredProviders)
}
