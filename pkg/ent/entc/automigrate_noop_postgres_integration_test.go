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

//go:build integration

package entc_test

import (
	"bytes"
	"context"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutoMigrateNoOp_Postgres(t *testing.T) {
	baseDSN := os.Getenv("SCION_TEST_POSTGRES_URL")
	if baseDSN == "" {
		baseDSN = os.Getenv("SCION_PG_TEST_DSN")
	}
	if baseDSN == "" {
		t.Skip("SCION_TEST_POSTGRES_URL (or SCION_PG_TEST_DSN) not set; skipping Postgres integration test")
	}
	ctx := context.Background()

	dsn := newIsolatedPostgresSchema(t, baseDSN)
	client, err := entc.OpenPostgres(dsn, entc.PoolConfig{MaxOpenConns: 5})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// First AutoMigrate on a fresh schema creates all tables and partial indexes.
	require.NoError(t, entc.AutoMigrate(ctx, client))

	// A second migration plan on the unchanged schema must be empty: Postgres's
	// normalized partial-index predicates (conversation_surface_external_ref,
	// conversation_deleted_at, and all other partial indexes) must not trigger
	// DROP+CREATE churn.
	var plan bytes.Buffer
	err = client.Schema.WriteTo(ctx, &plan, entc.AutoMigrateOptionsForTest(dialect.Postgres)...)
	require.NoError(t, err)
	assert.Empty(t, plan.String(),
		"second AutoMigrate on unchanged Postgres schema must plan no DDL changes; "+
			"if a new partial index drifted or an existing predicate changed, add or update its entry in postgresNormalizedIndexPredicates (pkg/ent/entc/pg_predicate_diff.go)")

	// Running AutoMigrate a second time succeeds cleanly.
	require.NoError(t, entc.AutoMigrate(ctx, client))

	// Genuine predicate changes must NOT be suppressed.
	sqlDrv, ok := entc.SQLDriver(client.Driver())
	require.True(t, ok)

	t.Run("genuine_predicate_change_still_plans", func(t *testing.T) {
		_, err := sqlDrv.DB().ExecContext(ctx, `DROP INDEX "conversation_surface_external_ref"`)
		require.NoError(t, err)
		_, err = sqlDrv.DB().ExecContext(ctx, `CREATE UNIQUE INDEX "conversation_surface_external_ref" ON "conversations" ("surface", "external_ref") WHERE external_ref <> 'other' AND deleted_at IS NULL`)
		require.NoError(t, err)

		var driftPlan bytes.Buffer
		err = client.Schema.WriteTo(ctx, &driftPlan, entc.AutoMigrateOptionsForTest(dialect.Postgres)...)
		require.NoError(t, err)
		assert.Contains(t, driftPlan.String(), `DROP INDEX "conversation_surface_external_ref"`)
		assert.Contains(t, driftPlan.String(), `CREATE UNIQUE INDEX "conversation_surface_external_ref"`)

		// Applying AutoMigrate repairs the drifted index, and the next plan is empty again.
		require.NoError(t, entc.AutoMigrate(ctx, client))
		var afterPlan bytes.Buffer
		err = client.Schema.WriteTo(ctx, &afterPlan, entc.AutoMigrateOptionsForTest(dialect.Postgres)...)
		require.NoError(t, err)
		assert.Empty(t, afterPlan.String())
	})

	t.Run("deleted_at_predicate_change_still_plans", func(t *testing.T) {
		_, err := sqlDrv.DB().ExecContext(ctx, `DROP INDEX "conversation_deleted_at"`)
		require.NoError(t, err)
		_, err = sqlDrv.DB().ExecContext(ctx, `CREATE INDEX "conversation_deleted_at" ON "conversations" ("deleted_at") WHERE deleted_at IS NULL`)
		require.NoError(t, err)

		var driftPlan bytes.Buffer
		err = client.Schema.WriteTo(ctx, &driftPlan, entc.AutoMigrateOptionsForTest(dialect.Postgres)...)
		require.NoError(t, err)
		assert.Contains(t, driftPlan.String(), `DROP INDEX "conversation_deleted_at"`)
		assert.Contains(t, driftPlan.String(), `CREATE INDEX "conversation_deleted_at"`)

		require.NoError(t, entc.AutoMigrate(ctx, client))
		var afterPlan bytes.Buffer
		err = client.Schema.WriteTo(ctx, &afterPlan, entc.AutoMigrateOptionsForTest(dialect.Postgres)...)
		require.NoError(t, err)
		assert.Empty(t, afterPlan.String())
	})
}
