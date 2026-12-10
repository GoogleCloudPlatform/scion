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
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestRuntimeBroker_HostOS(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewProjectStore(client)
	legacy := newRecordsTestBroker(t, ctx, s, "88888888-8888-8888-8888-888888888881", "hostos-legacy")

	got, err := s.GetRuntimeBroker(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Empty(t, got.HostOS, "unreported host OS defaults to empty")

	require.NoError(t, s.RefreshRuntimeBrokerState(ctx, legacy.ID, func(b *store.RuntimeBroker) bool {
		b.HostOS = "linux"
		return true
	}))
	got, err = s.GetRuntimeBroker(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, "linux", got.HostOS)

	// Clearing HostOS to empty persists.
	require.NoError(t, s.RefreshRuntimeBrokerState(ctx, legacy.ID, func(b *store.RuntimeBroker) bool {
		b.HostOS = ""
		return true
	}))
	got, err = s.GetRuntimeBroker(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Empty(t, got.HostOS)

	// Flat broker create and full-row update preserve HostOS.
	flat := &store.RuntimeBroker{
		ID:            "88888888-8888-8888-8888-888888888882",
		Name:          "hostos-flat",
		Slug:          "hostos-flat",
		HostOS:        "darwin",
		Status:        store.BrokerStatusOnline,
		Endpoint:      "https://flat.example.test",
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: "rt-hostos-flat", Type: "docker", DisplayName: "docker"},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, flat))
	cur, err := s.GetRuntimeBroker(ctx, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, "darwin", cur.HostOS)

	cur.HostOS = "linux"
	require.NoError(t, s.UpdateRuntimeBroker(ctx, cur))
	got, err = s.GetRuntimeBroker(ctx, flat.ID)
	require.NoError(t, err)
	assert.Equal(t, "linux", got.HostOS)
}

// The host_os column is additive: dropping it reproduces the pre-change schema,
// and AutoMigrate adds it back with existing rows reading empty.
func TestRuntimeBroker_HostOSColumnAdditiveUpgrade_SQLite(t *testing.T) {
	ctx := context.Background()
	dsn := "file:" + filepath.Join(t.TempDir(), "brokers.db")
	client, err := entc.OpenSQLite(dsn, entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, entc.AutoMigrate(ctx, client))
	raw, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	s := NewProjectStore(client)
	b := newRecordsTestBroker(t, ctx, s, "88888888-8888-8888-8888-888888888883", "hostos-upgrade")

	_, err = raw.ExecContext(ctx, "ALTER TABLE runtime_brokers DROP COLUMN host_os")
	require.NoError(t, err)
	require.NoError(t, entc.AutoMigrate(ctx, client))

	got, err := s.GetRuntimeBroker(ctx, b.ID)
	require.NoError(t, err)
	assert.Empty(t, got.HostOS)
	assert.Equal(t, "hostos-upgrade", got.Name)
}
