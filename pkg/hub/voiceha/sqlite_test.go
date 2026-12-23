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

package voiceha

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// TestVoiceContinuity_SQLite runs the shared Voice Mode continuity harness
// against a real Hub OS process backed by SQLite (SIGKILL + restart against
// the same database file), proving full offline compatibility without Docker
// or PostgreSQL.
func TestVoiceContinuity_SQLite(t *testing.T) {
	home := t.TempDir()
	dbPath := filepath.Join(home, "hub.db")
	backend := DBBackend{
		Dialect: "sqlite",
		DBPath:  dbPath,
	}

	hubA := StartHub(t, StartHubConfig{
		Name:    "hub-A-sqlite",
		Backend: backend,
		Home:    home,
	})

	sqlDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	cs, _ := backend.OpenCompositeStore(t)
	cluster := &haCluster{
		t:         t,
		backend:   backend,
		sqlDB:     sqlDB,
		store:     cs,
		contStore: cs.VoiceContinuity(),
		home:      home,
		twoHubs:   false,
		hubA:      hubA,
	}

	runVoiceContinuityScenarios(t, cluster)
}
