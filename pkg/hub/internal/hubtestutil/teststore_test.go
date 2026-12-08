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

package hubtestutil_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	entgo "entgo.io/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hook"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func storeDB(t *testing.T, s store.Store) *sql.DB {
	t.Helper()
	d, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok, "store %T exposes no DB()", s)
	db := d.DB()
	require.NotNil(t, db)
	return db
}

func TestNewTestStore_InMemoryIsolation(t *testing.T) {
	s1, err := hubtestutil.NewTestStore(t, ":memory:")
	require.NoError(t, err)
	s2, err := hubtestutil.NewTestStore(t, ":memory:")
	require.NoError(t, err)

	_, err = storeDB(t, s1).Exec(`CREATE TABLE hubtestutil_probe (x INTEGER)`)
	require.NoError(t, err)
	_, err = storeDB(t, s1).Exec(`INSERT INTO hubtestutil_probe (x) VALUES (1)`)
	require.NoError(t, err)

	s3, err := hubtestutil.NewTestStore(t, ":memory:")
	require.NoError(t, err)

	probe := func(s store.Store) int {
		var n int
		require.NoError(t, storeDB(t, s).QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE name = 'hubtestutil_probe'`).Scan(&n))
		return n
	}
	require.Equal(t, 1, probe(s1))
	require.Equal(t, 0, probe(s2))
	require.Equal(t, 0, probe(s3))
}

func TestNewTestStore_FilePathPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")

	s1, err := hubtestutil.NewTestStore(t, path)
	require.NoError(t, err)
	_, err = storeDB(t, s1).Exec(`CREATE TABLE persist_probe (x INTEGER)`)
	require.NoError(t, err)
	_, err = storeDB(t, s1).Exec(`INSERT INTO persist_probe (x) VALUES (42)`)
	require.NoError(t, err)
	require.NoError(t, s1.Close())

	s2, err := hubtestutil.NewTestStore(t, path)
	require.NoError(t, err)
	var got int
	require.NoError(t, storeDB(t, s2).QueryRow(`SELECT x FROM persist_probe`).Scan(&got))
	require.Equal(t, 42, got)
}

func TestNewTestStore_WithAgentHook(t *testing.T) {
	ctx := context.Background()
	ownerID := uuid.New()
	ownerHook := func(next ent.Mutator) ent.Mutator {
		return hook.AgentFunc(func(ctx context.Context, m *ent.AgentMutation) (ent.Value, error) {
			if m.Op().Is(entgo.OpCreate) {
				if _, hasOwner := m.OwnerID(); !hasOwner {
					m.SetOwnerID(ownerID)
				}
			}
			return next.Mutate(ctx, m)
		})
	}

	seedProjectAndAgent := func(t *testing.T, s store.Store) *store.Agent {
		t.Helper()
		proj := &store.Project{
			ID:   uuid.NewString(),
			Name: "test-proj",
			Slug: "test-proj-" + uuid.NewString()[:8],
		}
		require.NoError(t, s.CreateProject(ctx, proj))
		ag := &store.Agent{
			ID:        uuid.NewString(),
			Slug:      "ag-1",
			Name:      "ag-1",
			ProjectID: proj.ID,
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		return got
	}

	t.Run("NewTestStore_with_hook", func(t *testing.T) {
		s, err := hubtestutil.NewTestStore(t, ":memory:", nil, hubtestutil.WithAgentHook(nil, ownerHook))
		require.NoError(t, err)
		got := seedProjectAndAgent(t, s)
		require.Equal(t, ownerID.String(), got.OwnerID)
	})

	t.Run("NewTestStore_without_hook", func(t *testing.T) {
		s, err := hubtestutil.NewTestStore(t, ":memory:")
		require.NoError(t, err)
		got := seedProjectAndAgent(t, s)
		require.Empty(t, got.OwnerID)
	})

	t.Run("OpenMigratedTestStore_with_hook", func(t *testing.T) {
		s, err := hubtestutil.OpenMigratedTestStore(t, hubtestutil.WithAgentHook(ownerHook))
		require.NoError(t, err)
		got := seedProjectAndAgent(t, s)
		require.Equal(t, ownerID.String(), got.OwnerID)
	})

	t.Run("OpenMigratedTestStore_without_hook", func(t *testing.T) {
		s, err := hubtestutil.OpenMigratedTestStore(t)
		require.NoError(t, err)
		got := seedProjectAndAgent(t, s)
		require.Empty(t, got.OwnerID)
	})
}
