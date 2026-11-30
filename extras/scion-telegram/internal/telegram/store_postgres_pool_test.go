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

package telegram

import (
	"database/sql"
	"testing"
)

func TestApplyPostgresPoolCaps(t *testing.T) {
	openDummy := func(t *testing.T) *sql.DB {
		t.Helper()
		db, err := sql.Open("pgx", "postgres://user:pass@localhost:5432/scion?sslmode=disable")
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}

	t.Run("default applied when zero or negative", func(t *testing.T) {
		for _, in := range []int{0, -1} {
			db := openDummy(t)
			applyPostgresPoolCaps(db, in)
			if got := db.Stats().MaxOpenConnections; got != DefaultPostgresMaxOpenConns {
				t.Fatalf("applyPostgresPoolCaps(%d): MaxOpenConnections = %d, want %d", in, got, DefaultPostgresMaxOpenConns)
			}
		}
	})

	t.Run("explicit positive cap applied", func(t *testing.T) {
		db := openDummy(t)
		applyPostgresPoolCaps(db, 7)
		if got := db.Stats().MaxOpenConnections; got != 7 {
			t.Fatalf("applyPostgresPoolCaps(7): MaxOpenConnections = %d, want 7", got)
		}
	})
}
