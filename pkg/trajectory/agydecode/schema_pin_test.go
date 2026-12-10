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

package agydecode

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

func TestAntigravitySchemaPin(t *testing.T) {
	pinned := shipper.PinnedAntigravitySQLiteSchema()

	t.Run("pinned_fixture_matches", func(t *testing.T) {
		dbPath := buildMultiCallFixtureDB(t)
		if err := shipper.ValidateSQLiteSchema(context.Background(), dbPath, pinned); err != nil {
			t.Fatalf("antigravity fixture schema drifted from pinned schema: %v", err)
		}
	})

	t.Run("rejects_extra_table", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "extra-table.db")
		db := createAgySchemaDB(t, dbPath)
		if _, err := db.Exec(`CREATE TABLE unexpected_table (id INTEGER PRIMARY KEY, val TEXT)`); err != nil {
			_ = db.Close()
			t.Fatalf("create extra table: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		err := shipper.ValidateSQLiteSchema(context.Background(), dbPath, pinned)
		if !errors.Is(err, shipper.ErrSnapshotSchemaMismatch) {
			t.Fatalf("expected ErrSnapshotSchemaMismatch for extra table, got %v", err)
		}
		if !strings.Contains(err.Error(), "unexpected_table") {
			t.Fatalf("error %q did not name unexpected_table", err.Error())
		}
	})

	t.Run("rejects_missing_table", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "missing-table.db")
		db := createAgySchemaDB(t, dbPath)
		if _, err := db.Exec(`DROP TABLE battle_mode_infos`); err != nil {
			_ = db.Close()
			t.Fatalf("drop table: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		err := shipper.ValidateSQLiteSchema(context.Background(), dbPath, pinned)
		if !errors.Is(err, shipper.ErrSnapshotSchemaMismatch) {
			t.Fatalf("expected ErrSnapshotSchemaMismatch for missing table, got %v", err)
		}
		if !strings.Contains(err.Error(), "battle_mode_infos") {
			t.Fatalf("error %q did not name battle_mode_infos", err.Error())
		}
	})

	t.Run("rejects_extra_column", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "extra-column.db")
		db := createAgySchemaDB(t, dbPath)
		if _, err := db.Exec(`ALTER TABLE steps ADD COLUMN extra_col TEXT`); err != nil {
			_ = db.Close()
			t.Fatalf("add extra column: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		err := shipper.ValidateSQLiteSchema(context.Background(), dbPath, pinned)
		if !errors.Is(err, shipper.ErrSnapshotSchemaMismatch) {
			t.Fatalf("expected ErrSnapshotSchemaMismatch for extra column, got %v", err)
		}
		if !strings.Contains(err.Error(), "steps") || !strings.Contains(err.Error(), "extra_col") {
			t.Fatalf("error %q did not name table and extra_col", err.Error())
		}
	})
}
