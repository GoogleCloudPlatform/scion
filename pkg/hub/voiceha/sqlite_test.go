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
	"net"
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

// TestStartHub_RetriesRealProcessOnBusyPort proves that StartHub's retry loop
// recovers when freePort's chosen port is already bound by another listener
// before the spawned Hub OS process binds it.
func TestStartHub_RetriesRealProcessOnBusyPort(t *testing.T) {
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen busy port: %v", err)
	}
	t.Cleanup(func() { _ = busyLn.Close() })
	busyPort := busyLn.Addr().(*net.TCPAddr).Port

	home := t.TempDir()
	cfg := StartHubConfig{
		Name: "hub-busy-port-retry",
		Backend: DBBackend{
			Dialect: "sqlite",
			DBPath:  filepath.Join(home, "hub.db"),
		},
		Home: home,
	}

	bin := ScionBinary(t)
	attempts := 0
	h, err := startHubWithRetry(t, cfg, startHubMaxAttempts, func() int {
		attempts++
		if attempts == 1 {
			return busyPort
		}
		return freePort(t)
	}, func(port int) (*HubProc, bool, error) {
		return startHubAttempt(t, bin, cfg, port)
	})
	if err != nil {
		t.Fatalf("expected retry to recover from busy port %d: %v", busyPort, err)
	}
	t.Cleanup(func() { h.Stop() })

	if attempts < 2 {
		t.Fatalf("expected at least 2 attempts (busy port then fresh port), got %d", attempts)
	}
	if h.Port == busyPort {
		t.Fatalf("expected recovered hub on a fresh port, still got busy port %d", busyPort)
	}
}
