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

package entc_test

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureChatSearchTrigramIndex_NonPostgresNoOp(t *testing.T) {
	ctx := context.Background()
	for _, d := range []string{dialect.SQLite, "sqlite3", ""} {
		status, err := entc.EnsureChatSearchTrigramIndex(ctx, nil, d, nil)
		require.NoError(t, err, "dialect %q", d)
		assert.Equal(t, entc.TrigramIndexSkippedDialect, status, "dialect %q", d)

		status, err = entc.EnsureChatSearchTrigramIndexWithAdvisoryLock(ctx, nil, d, 0x5C100042, nil)
		require.NoError(t, err, "with lock dialect %q", d)
		assert.Equal(t, entc.TrigramIndexSkippedDialect, status, "with lock dialect %q", d)
	}
}

func TestEnsureChatSearchTrigramIndex_PostgresNilDB(t *testing.T) {
	for _, d := range []string{dialect.Postgres, "pgx", "postgresql"} {
		status, err := entc.EnsureChatSearchTrigramIndex(context.Background(), nil, d, nil)
		require.Error(t, err, "dialect %q", d)
		assert.Empty(t, status, "dialect %q", d)

		status, err = entc.EnsureChatSearchTrigramIndexWithAdvisoryLock(context.Background(), nil, d, 0x5C100042, nil)
		require.Error(t, err, "with lock dialect %q", d)
		assert.Empty(t, status, "with lock dialect %q", d)
	}
}
