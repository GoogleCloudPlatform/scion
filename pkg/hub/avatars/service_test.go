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

package avatars

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestDefaultCatalog_PocketBotsParity(t *testing.T) {
	cat := DefaultCatalog()
	fam, ok := cat.Family(config.AgentAvatarsPocketBots)
	require.True(t, ok)
	assert.Equal(t, "pocket-bots", fam.ID)
	assert.Equal(t, "1", fam.Version)
	assert.Len(t, fam.Bodies, 20)
	assert.Len(t, fam.Palettes, 5)
	assert.Equal(t, []string{
		"pip", "mox", "dot", "bit", "rover",
		"bell", "fin", "relay", "skiff", "bolt",
		"otto", "tug", "luma", "scout", "atlas",
		"rotor", "comet", "echo", "blink", "crab",
	}, fam.Bodies)
	assert.Equal(t, []string{"jade", "copper", "sky", "iris", "honey"}, fam.Palettes)
}

func TestService_100UniqueSilhouettesFirstAnd101stLeastUsed(t *testing.T) {
	ctx := context.Background()
	st := entadapter.NewAgentAvatarStore(enttest.NewClient(t))
	svc := NewService(st, nil)
	projectID := uuid.NewString()

	baseTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	seenBodiesFirst20 := make(map[string]bool)
	seenCombos := make(map[string]int)

	for i := 0; i < 100; i++ {
		ref := AgentRef{
			ID:        uuid.NewString(),
			ProjectID: projectID,
			CreatedAt: baseTime.Add(time.Duration(i) * time.Second),
		}
		av, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, ref)
		require.NoError(t, err)
		require.NotNil(t, av)
		assert.Equal(t, "pocket-bots", av.Family)
		assert.Equal(t, "1", av.Version)

		if i < 20 {
			assert.False(t, seenBodiesFirst20[av.Body], "agent %d repeated silhouette %q before all 20 silhouettes were used", i, av.Body)
			seenBodiesFirst20[av.Body] = true
		}

		key := av.Body + ":" + av.Palette
		assert.Equal(t, 0, seenCombos[key], "agent %d duplicated combo %q within first 100 agents", i, key)
		seenCombos[key] = 1
	}
	assert.Len(t, seenBodiesFirst20, 20)
	assert.Len(t, seenCombos, 100)

	// 101st agent reuses a least-used combination (count becomes 2).
	agent101 := AgentRef{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: baseTime.Add(101 * time.Second)}
	av101, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, agent101)
	require.NoError(t, err)
	require.NotNil(t, av101)
	key101 := av101.Body + ":" + av101.Palette
	assert.Equal(t, 1, seenCombos[key101])
	seenCombos[key101]++

	// 102nd agent picks a different least-used combination (still count 1 -> 2),
	// never stacking onto 101st's combo.
	agent102 := AgentRef{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: baseTime.Add(102 * time.Second)}
	av102, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, agent102)
	require.NoError(t, err)
	require.NotNil(t, av102)
	key102 := av102.Body + ":" + av102.Palette
	assert.NotEqual(t, key101, key102, "102nd agent must pick a least-used combo rather than repeating 101st")
	assert.NotEqual(t, av101.Body, av102.Body, "102nd agent should prefer a less-used silhouette")
}

func TestService_IdempotencyAndCrossClientConsistency(t *testing.T) {
	ctx := context.Background()
	st := entadapter.NewAgentAvatarStore(enttest.NewClient(t))
	svc1 := NewService(st, nil)
	svc2 := NewService(st, nil)
	projectID := uuid.NewString()
	ref := AgentRef{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: time.Now().UTC()}

	first, err := svc1.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, ref)
	require.NoError(t, err)
	require.NotNil(t, first)

	// Repeated calls from another service instance return the exact same assignment.
	for i := 0; i < 5; i++ {
		again, err := svc2.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, ref)
		require.NoError(t, err)
		assert.Equal(t, first, again)
	}
}

func TestService_ConcurrentCreatesAndSameAgentIdempotency(t *testing.T) {
	ctx := context.Background()
	st := entadapter.NewAgentAvatarStore(enttest.NewClient(t))
	svc := NewService(st, nil)
	projectID := uuid.NewString()

	const numAgents = 25
	results := make([]*store.ResolvedAgentAvatar, numAgents)
	errs := make([]error, numAgents)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < numAgents; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ref := AgentRef{
				ID:        uuid.NewString(),
				ProjectID: projectID,
				CreatedAt: time.Now().UTC().Add(time.Duration(idx) * time.Millisecond),
			}
			results[idx], errs[idx] = svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, ref)
		}(i)
	}
	close(start)
	wg.Wait()

	combos := make(map[string]bool, numAgents)
	for i := 0; i < numAgents; i++ {
		require.NoError(t, errs[i], "goroutine %d failed", i)
		require.NotNil(t, results[i], "goroutine %d returned nil", i)
		key := results[i].Body + ":" + results[i].Palette
		assert.False(t, combos[key], "concurrent creates produced duplicate combo %q", key)
		combos[key] = true
	}

	// Concurrent resolution for the SAME agent must return the identical portrait.
	sameAgent := AgentRef{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: time.Now().UTC()}
	const readers = 12
	sameResults := make([]*store.ResolvedAgentAvatar, readers)
	sameErrs := make([]error, readers)
	startSame := make(chan struct{})
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startSame
			sameResults[idx], sameErrs[idx] = svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, sameAgent)
		}(i)
	}
	close(startSame)
	wg.Wait()

	require.NoError(t, sameErrs[0])
	require.NotNil(t, sameResults[0])
	for i := 1; i < readers; i++ {
		require.NoError(t, sameErrs[i])
		assert.Equal(t, sameResults[0], sameResults[i])
	}
}

type conflictInjectingStore struct {
	store.AgentAvatarStore
	conflictsRemaining atomic.Int32
}

func (c *conflictInjectingStore) CreateAgentAvatar(ctx context.Context, avatar *store.AgentAvatar) error {
	if c.conflictsRemaining.Add(-1) >= 0 {
		return store.ErrAlreadyExists
	}
	return c.AgentAvatarStore.CreateAgentAvatar(ctx, avatar)
}

func TestService_ConflictRetrySucceeds(t *testing.T) {
	ctx := context.Background()
	base := entadapter.NewAgentAvatarStore(enttest.NewClient(t))
	inject := &conflictInjectingStore{AgentAvatarStore: base}
	inject.conflictsRemaining.Store(3)

	svc := NewService(inject, nil)
	ref := AgentRef{ID: uuid.NewString(), ProjectID: uuid.NewString(), CreatedAt: time.Now().UTC()}

	av, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, ref)
	require.NoError(t, err)
	require.NotNil(t, av)
	assert.Less(t, inject.conflictsRemaining.Load(), int32(0), "expected retries to consume all injected conflicts")
}

func TestService_RestartPersistenceSQLite(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "avatars.db")
	projectID := uuid.NewString()
	agentA := AgentRef{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: time.Now().UTC()}
	agentB := AgentRef{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: time.Now().UTC().Add(time.Second)}

	// First Hub process opens SQLite, assigns two agents, then shuts down.
	client1, err := entc.OpenSQLite(dbPath, entc.PoolConfig{})
	require.NoError(t, err)
	require.NoError(t, entc.AutoMigrate(ctx, client1))
	svc1 := NewService(entadapter.NewAgentAvatarStore(client1), nil)
	before, err := svc1.ResolveForAgents(ctx, config.AgentAvatarsPocketBots, []AgentRef{agentA, agentB})
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.NoError(t, client1.Close())

	// Second Hub process reopens the same SQLite file.
	client2, err := entc.OpenSQLite(dbPath, entc.PoolConfig{})
	require.NoError(t, err)
	defer func() { _ = client2.Close() }()
	svc2 := NewService(entadapter.NewAgentAvatarStore(client2), nil)
	after, err := svc2.ResolveForAgents(ctx, config.AgentAvatarsPocketBots, []AgentRef{agentA, agentB})
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestService_SettingsChangesAndMissingPackFallback(t *testing.T) {
	ctx := context.Background()
	st := entadapter.NewAgentAvatarStore(enttest.NewClient(t))

	// Two-family catalog to exercise family switching and mix retention.
	fieldNotes := Family{
		ID:       "field-notes",
		Version:  "1",
		Name:     "Field Notes",
		Bodies:   []string{"fern", "moss"},
		Palettes: []string{"sage", "ochre"},
	}
	pocketBots, _ := DefaultCatalog().Family(config.AgentAvatarsPocketBots)
	dualCat := NewCatalog(pocketBots, fieldNotes)
	svc := NewService(st, dualCat)

	projectID := uuid.NewString()
	agentA := AgentRef{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: time.Now().UTC()}

	// 1. Assign in pocket-bots.
	pbA, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, agentA)
	require.NoError(t, err)
	require.NotNil(t, pbA)
	assert.Equal(t, "pocket-bots", pbA.Family)

	// 2. Turn Off: returns nil while preserving stored assignment.
	offA, err := svc.ResolveForAgent(ctx, config.AgentAvatarsOff, agentA)
	require.NoError(t, err)
	assert.Nil(t, offA)

	// 3. Turn pocket-bots back on: restores exact same face.
	restoredA, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, agentA)
	require.NoError(t, err)
	assert.Equal(t, pbA, restoredA)

	// 4. Switch to mix: preserves compatible pocket-bots assignment.
	mixA, err := svc.ResolveForAgent(ctx, config.AgentAvatarsMix, agentA)
	require.NoError(t, err)
	assert.Equal(t, pbA, mixA)

	// 5. Switch to field-notes: resolves once for field-notes while retaining pocket-bots row.
	fnA, err := svc.ResolveForAgent(ctx, "field-notes", agentA)
	require.NoError(t, err)
	require.NotNil(t, fnA)
	assert.Equal(t, "field-notes", fnA.Family)

	// 6. Switch back to pocket-bots: restores original pocket-bots face.
	backToPB, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, agentA)
	require.NoError(t, err)
	assert.Equal(t, pbA, backToPB)

	// 7. Missing pack fallback: create a service whose catalog lacks field-notes.
	pbOnlySvc := NewService(st, DefaultCatalog())
	missingFN, err := pbOnlySvc.ResolveForAgent(ctx, "field-notes", agentA)
	require.NoError(t, err)
	assert.Nil(t, missingFN, "missing pack must fall back to nil")

	// Stored field-notes row is still preserved in DB and resolves once pack returns.
	rows, err := st.ListAgentAvatarsByAgentIDs(ctx, []string{agentA.ID})
	require.NoError(t, err)
	assert.Len(t, rows, 2, "both family rows must be preserved across missing-pack fallback")

	restoredFN, err := svc.ResolveForAgent(ctx, "field-notes", agentA)
	require.NoError(t, err)
	assert.Equal(t, fnA, restoredFN)
}

func TestService_ExplicitAssignmentAndValidation(t *testing.T) {
	ctx := context.Background()
	st := entadapter.NewAgentAvatarStore(enttest.NewClient(t))
	svc := NewService(st, nil)
	projectID := uuid.NewString()
	agentA := uuid.NewString()
	agentB := uuid.NewString()

	// Invalid requests rejected with *ValidationError.
	for _, tc := range []struct {
		name string
		req  ExplicitRequest
	}{
		{"empty family", ExplicitRequest{Body: "pip", Palette: "jade"}},
		{"unknown family", ExplicitRequest{Family: "nope", Body: "pip", Palette: "jade"}},
		{"unknown body", ExplicitRequest{Family: "pocket-bots", Body: "nope", Palette: "jade"}},
		{"unknown palette", ExplicitRequest{Family: "pocket-bots", Body: "pip", Palette: "nope"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.SetExplicit(ctx, projectID, agentA, tc.req)
			var valErr *ValidationError
			require.ErrorAs(t, err, &valErr)
		})
	}

	// Valid explicit selection for agentA.
	gotA, err := svc.SetExplicit(ctx, projectID, agentA, ExplicitRequest{
		Family:  "pocket-bots",
		Body:    "pip",
		Palette: "jade",
	})
	require.NoError(t, err)
	assert.Equal(t, &store.ResolvedAgentAvatar{
		Family:  "pocket-bots",
		Version: "1",
		Body:    "pip",
		Palette: "jade",
	}, gotA)

	// AgentB can explicitly request the same combo (deliberately fixed portrait may repeat).
	gotB, err := svc.SetExplicit(ctx, projectID, agentB, ExplicitRequest{
		Family:  "pocket-bots",
		Body:    "pip",
		Palette: "jade",
	})
	require.NoError(t, err)
	assert.Equal(t, gotA, gotB)

	// Updating agentA to a different combo persists and resolves cleanly.
	updatedA, err := svc.SetExplicit(ctx, projectID, agentA, ExplicitRequest{
		Family:  "pocket-bots",
		Body:    "crab",
		Palette: "honey",
	})
	require.NoError(t, err)
	assert.Equal(t, "crab", updatedA.Body)
	assert.Equal(t, "honey", updatedA.Palette)

	resolvedA, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, AgentRef{ID: agentA, ProjectID: projectID})
	require.NoError(t, err)
	assert.Equal(t, updatedA, resolvedA)
}

func TestService_DeterministicBackfillOrder(t *testing.T) {
	ctx := context.Background()
	st := entadapter.NewAgentAvatarStore(enttest.NewClient(t))
	svc := NewService(st, nil)
	projectID := uuid.NewString()

	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	refs := []AgentRef{
		{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: t0.Add(2 * time.Second)},
		{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: t0},
		{ID: uuid.NewString(), ProjectID: projectID, CreatedAt: t0.Add(time.Second)},
	}

	resolved, err := svc.ResolveForAgents(ctx, config.AgentAvatarsPocketBots, refs)
	require.NoError(t, err)
	require.Len(t, resolved, 3)

	// All 3 receive distinct silhouettes.
	bodies := map[string]bool{}
	for _, ref := range refs {
		av := resolved[ref.ID]
		require.NotNil(t, av)
		assert.False(t, bodies[av.Body], fmt.Sprintf("duplicate body %q", av.Body))
		bodies[av.Body] = true
	}
}
