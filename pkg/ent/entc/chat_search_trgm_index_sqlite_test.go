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

package entc_test

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureChatSearchTrigramIndex_SQLiteNoOp(t *testing.T) {
	ctx := context.Background()

	client, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	require.NoError(t, entc.AutoMigrate(ctx, client))

	db := entc.SQLDB(client.Driver())
	require.NotNil(t, db)

	status, err := entc.EnsureChatSearchTrigramIndex(ctx, db, dialect.SQLite, nil)
	require.NoError(t, err)
	assert.Equal(t, entc.TrigramIndexSkippedDialect, status)

	// Confirm no Postgres-only index was created and SQLite messages queries still work.
	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&count))
	assert.Equal(t, 0, count)
}
