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
	"database/sql"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// newIsolatedPostgresSchema creates a uniquely named, empty schema in the
// database dsn points at, registers a cleanup that drops it, and returns dsn
// with its search_path set to that schema. Ent creates and queries tables
// unqualified, so each integration test lands in its own schema and leaves
// the rest of the database untouched.
func newIsolatedPostgresSchema(t *testing.T, dsn string) string {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open postgres for schema setup: %v", err)
	}
	schema := "entc_it_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := db.Exec("CREATE SCHEMA " + schema); err != nil {
		_ = db.Close()
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE"); err != nil {
			t.Logf("warning: drop schema %s: %v", schema, err)
		}
		_ = db.Close()
	})
	scoped, err := withSearchPath(dsn, schema)
	if err != nil {
		t.Fatalf("build schema-scoped dsn: %v", err)
	}
	return scoped
}

// withSearchPath returns dsn with the search_path connection parameter set to
// schema. It accepts both URL-style ("postgres://...") and libpq keyword/value
// ("host=... dbname=...") DSNs; pgx sends the parameter as a startup setting
// on every pooled connection.
func withSearchPath(dsn, schema string) (string, error) {
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		return dsn + " search_path=" + schema, nil
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String(), nil
}
